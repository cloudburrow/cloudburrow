//go:build compat

package compat

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigquery/connection/apiv1/connectionpb"
	"cloud.google.com/go/iam"

	"github.com/cloudburrow/cloudburrow/internal/embedding"
)

// TestBigQueryMLAnnotateImage (#1773): a remote model over a Cloud AI
// service, through the official cloud.google.com/go/bigquery, storage and
// bigquery/connection/apiv1 clients: CREATE MODEL … REMOTE WITH
// CONNECTION … OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_VISION_V1'),
// models.get answering remoteModelInfo.remoteServiceType (the generated
// bigquery/v2 client), and ML.ANNOTATE_IMAGE over an object table:
// DOCUMENT_TEXT_DETECTION reads a scanned page's text (local Tesseract,
// never Google) into ml_annotate_image_result's fullTextAnnotation with
// an empty ml_annotate_image_status, with each word's box in
// textAnnotations and the page's blocks, paragraphs, words and symbols
// (#1799), and an object that is not an image
// is "Bad image data." in its row's status; the object table's columns
// are kept. IMAGE_PROPERTIES answers the page's dominant colors and a
// crop hint (#1799). LOGO_DETECTION (no local model) is refused 501;
// ML.GENERATE_TEXT of the Vision model and ML.ANNOTATE_IMAGE
// over a query are 400.
//
// covers: bigquery.jobs.query, bigquery.models.get
func TestBigQueryMLAnnotateImage(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c, ds, id := visionObjectTable(t, h)
	run := func(sql string) error { return mlRun(h, c, sql) }
	conn := c.Project() + ".us." + id
	ctx := h.Context()

	if err := run(fmt.Sprintf("CREATE MODEL `%s.vision` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_VISION_V1')", ds, conn)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_VISION_V1: %v", err)
	}
	md, err := generatedBigQuery(t, h).Models.Get(c.Project(), ds, "vision").Context(ctx).Do()
	if err != nil {
		t.Fatalf("models.get: %v", err)
	}
	if md.RemoteModelInfo == nil || md.RemoteModelInfo.RemoteServiceType != "CLOUD_AI_VISION_V1" || md.RemoteModelInfo.Endpoint != "" ||
		!strings.HasSuffix(md.RemoteModelInfo.Connection, "/connections/"+id) {
		t.Errorf("remoteModelInfo: %+v", md.RemoteModelInfo)
	}

	rows := mlQuery(t, h, c, fmt.Sprintf("SELECT uri, content_type, ml_annotate_image_status AS status, "+
		"JSON_VALUE(ml_annotate_image_result, '$.fullTextAnnotation.text') AS text, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.textAnnotations')) AS annotations, "+
		"JSON_VALUE(ml_annotate_image_result, '$.textAnnotations[1].description') AS word, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.textAnnotations[1].boundingPoly.vertices')) AS corners, "+
		"JSON_VALUE(ml_annotate_image_result, '$.fullTextAnnotation.pages[0].blocks[0].blockType') AS block_type, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.fullTextAnnotation.pages[0].blocks[0].paragraphs[0].words[0].symbols')) AS symbols "+
		"FROM ML.ANNOTATE_IMAGE(MODEL `%s.vision`, TABLE `%s.images`, STRUCT(['document_text_detection'] AS vision_features)) ORDER BY uri", ds, ds))
	if len(rows) != 2 {
		t.Fatalf("rows: %v", rows)
	}
	if !strings.HasSuffix(fmt.Sprint(rows[0]["uri"]), "/img/broken.png") || rows[0]["status"] != "Bad image data." || rows[0]["text"] != nil {
		t.Errorf("broken image row: %v", rows[0])
	}
	if text, _ := rows[1]["text"].(string); rows[1]["status"] != "" || !strings.Contains(text, "INVOICE No. 2026-0417") || rows[1]["content_type"] != "image/png" {
		t.Errorf("scanned page row: %v", rows[1])
	}
	// Word and block boxes (#1799): the whole text, then a word an entry
	// with its four corners; blocks of paragraphs of words of symbols.
	annotations, _ := rows[1]["annotations"].(int64)
	symbols, _ := rows[1]["symbols"].(int64)
	if r := rows[1]; r["corners"] != int64(4) || r["block_type"] != "TEXT" || r["word"] == nil || r["word"] == "" || annotations < 5 || symbols < 1 {
		t.Errorf("text boxes of the scanned page: %v", r)
	}

	// IMAGE_PROPERTIES (#1799), computed from the pixels: the scanned
	// page is mostly white paper, so its first dominant color is near
	// white and covers most of it; and a whole-image crop hint.
	rows = mlQuery(t, h, c, fmt.Sprintf("SELECT uri, ml_annotate_image_status AS status, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.imagePropertiesAnnotation.dominantColors.colors')) AS n, "+
		"LAX_INT64(ml_annotate_image_result.imagePropertiesAnnotation.dominantColors.colors[0].color.red) AS red, "+
		"LAX_FLOAT64(ml_annotate_image_result.imagePropertiesAnnotation.dominantColors.colors[0].pixelFraction) AS fraction, "+
		"LAX_FLOAT64(ml_annotate_image_result.cropHintsAnnotation.cropHints[0].importanceFraction) AS importance, "+
		"JSON_VALUE(ml_annotate_image_result, '$.fullTextAnnotation.text') AS text "+
		"FROM ML.ANNOTATE_IMAGE(MODEL `%s.vision`, TABLE `%s.images`, STRUCT(['IMAGE_PROPERTIES'] AS vision_features)) ORDER BY uri", ds, ds))
	if len(rows) != 2 || rows[0]["status"] != "Bad image data." {
		t.Fatalf("IMAGE_PROPERTIES rows: %v", rows)
	}
	r := rows[1]
	red, _ := r["red"].(int64)
	fraction, _ := r["fraction"].(float64)
	n, _ := r["n"].(int64)
	if r["status"] != "" || r["text"] != nil || r["importance"] != 1.0 || red < 200 || fraction < 0.5 || n < 1 || n > 10 {
		t.Errorf("IMAGE_PROPERTIES of the scanned page: %v", r)
	}

	if err := run(fmt.Sprintf("SELECT * FROM ML.ANNOTATE_IMAGE(MODEL `%s.vision`, TABLE `%s.images`, STRUCT(['logo_detection'] AS vision_features))", ds, ds)); err == nil ||
		!strings.Contains(err.Error(), "Not implemented here") || !strings.Contains(err.Error(), "LOGO_DETECTION") {
		t.Errorf("LOGO_DETECTION: %v", err)
	}
	if err := run(fmt.Sprintf("SELECT * FROM ML.GENERATE_TEXT(MODEL `%s.vision`, (SELECT 'hi' AS prompt))", ds)); err == nil ||
		!strings.Contains(err.Error(), "ML.ANNOTATE_IMAGE") {
		t.Errorf("ML.GENERATE_TEXT of a Vision model: %v", err)
	}
	if err := run(fmt.Sprintf("SELECT * FROM ML.ANNOTATE_IMAGE(MODEL `%s.vision`, (SELECT * FROM `%s.images`), STRUCT(['text_detection'] AS vision_features))", ds, ds)); err == nil ||
		!strings.Contains(err.Error(), "object table") {
		t.Errorf("over a query: %v", err)
	}
}

// visionObjectTable makes a Cloud resource connection its service account
// may use, a dataset, and an object table `images` over a bucket holding
// the scanned page (img/scan.png) and an object that is not an image
// (img/broken.png), and any extra objects: the client, the dataset and the
// connection's ID.
func visionObjectTable(t *testing.T, h *Harness, extra ...map[string][]byte) (*bigquery.Client, string, string) {
	t.Helper()
	c, project := bigqueryClient(t, h)
	cc, _ := remoteConnectionClient(t, h)
	sc := storageClient(t, h)
	ctx := h.Context()
	page, err := os.ReadFile("../../internal/ocr/testdata/scan.png")
	if err != nil {
		t.Fatal(err)
	}
	id := strings.ReplaceAll(h.Project(), "-", "_") + "_vision"
	cn, err := cc.CreateConnection(ctx, &connectionpb.CreateConnectionRequest{Parent: "projects/" + project + "/locations/us", ConnectionId: id,
		Connection: &connectionpb.Connection{Properties: &connectionpb.Connection_CloudResource{CloudResource: &connectionpb.CloudResourceProperties{}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	t.Cleanup(func() { _ = cc.DeleteConnection(ctx, &connectionpb.DeleteConnectionRequest{Name: cn.Name}) })
	grantRemoteModel(t, h, cc, project, cn)
	conn := project + ".us." + id

	ds := "compat_vision_" + strings.ReplaceAll(h.Project(), "-", "_")
	if err := c.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("Dataset.Create: %v", err)
	}
	t.Cleanup(func() { _ = c.Dataset(ds).DeleteWithContents(ctx) })
	bh := sc.Bucket(strings.ReplaceAll(h.Project(), "_", "-") + "-vision")
	if err := bh.Create(ctx, h.Project(), nil); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	t.Cleanup(func() { emptyAndDelete(ctx, bh) })
	objects := map[string][]byte{"img/scan.png": page, "img/broken.png": []byte("not an image")}
	for _, e := range extra {
		for k, v := range e {
			objects[k] = v
		}
	}
	for name, data := range objects {
		w := bh.Object(name).NewWriter(ctx)
		w.ContentType = "image/png"
		switch {
		case strings.HasSuffix(name, ".pdf"):
			w.ContentType = "application/pdf"
		case strings.HasSuffix(name, ".docx"):
			w.ContentType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	pol, err := bh.IAM().Policy(ctx)
	if err != nil {
		t.Fatalf("bucket IAM Policy: %v", err)
	}
	pol.Add("serviceAccount:"+cn.GetCloudResource().GetServiceAccountId(), iam.RoleName("roles/storage.objectViewer"))
	if err := bh.IAM().SetPolicy(ctx, pol); err != nil {
		t.Fatalf("bucket IAM SetPolicy: %v", err)
	}
	run := func(sql string) error { return mlRun(h, c, sql) }
	if err := run(fmt.Sprintf("CREATE EXTERNAL TABLE `%s.images` WITH CONNECTION `%s` OPTIONS(object_metadata = 'SIMPLE', uris = ['gs://%s/img/*'])",
		ds, conn, bh.BucketName())); err != nil {
		t.Fatalf("CREATE EXTERNAL TABLE: %v", err)
	}
	return c, ds, id
}

// EnvVisionLabels, when set, runs TestBigQueryMLAnnotateImageLabels: its
// instance fetches MediaPipe's EfficientNet-Lite0 classifier (18.6 MB,
// from storage.googleapis.com) the first time it labels an image.
const EnvVisionLabels = "CLOUDBURROW_TEST_VISION_LABELS"

// TestBigQueryMLAnnotateImageLabels (#1799): ML.ANNOTATE_IMAGE's
// LABEL_DETECTION through the official cloud.google.com/go/bigquery,
// storage and bigquery/connection/apiv1 clients, answered by MediaPipe's
// EfficientNet-Lite0 run locally (never Vision): the scanned page's
// labelAnnotations, ten by default, most probable first, each with a
// description, a score in [0, 1] equal to its topicality and no mid (the
// labels are ImageNet's, with no Knowledge Graph ID); its top label is
// "web site", as the unit test measured; an object that is not an image is
// "Bad image data.".
//
// covers: bigquery.jobs.query
func TestBigQueryMLAnnotateImageLabels(t *testing.T) {
	if os.Getenv(EnvVisionLabels) == "" {
		t.Skip("set " + EnvVisionLabels + " to run LABEL_DETECTION: the instance fetches MediaPipe's EfficientNet-Lite0 (18.6 MB)")
	}
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c, ds, id := visionObjectTable(t, h)
	if err := mlRun(h, c, fmt.Sprintf("CREATE MODEL `%s.vision` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_VISION_V1')",
		ds, c.Project()+".us."+id)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_VISION_V1: %v", err)
	}
	rows := mlQuery(t, h, c, fmt.Sprintf("SELECT uri, ml_annotate_image_status AS status, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.labelAnnotations')) AS n, "+
		"JSON_VALUE(ml_annotate_image_result, '$.labelAnnotations[0].description') AS top, "+
		"LAX_FLOAT64(ml_annotate_image_result.labelAnnotations[0].score) AS score, "+
		"LAX_FLOAT64(ml_annotate_image_result.labelAnnotations[0].topicality) AS topicality, "+
		"LAX_FLOAT64(ml_annotate_image_result.labelAnnotations[1].score) AS second, "+
		"JSON_VALUE(ml_annotate_image_result, '$.labelAnnotations[0].mid') AS mid "+
		"FROM ML.ANNOTATE_IMAGE(MODEL `%s.vision`, TABLE `%s.images`, STRUCT(['LABEL_DETECTION'] AS vision_features)) ORDER BY uri", ds, ds))
	if len(rows) != 2 || rows[0]["status"] != "Bad image data." {
		t.Fatalf("LABEL_DETECTION rows: %v", rows)
	}
	r := rows[1]
	score, _ := r["score"].(float64)
	second, _ := r["second"].(float64)
	if r["status"] != "" || r["n"] != int64(10) || r["top"] != "web site" || score <= 0 || score > 1 || r["topicality"] != r["score"] ||
		second > score || r["mid"] != nil {
		t.Errorf("LABEL_DETECTION of the scanned page: %v", r)
	}
}

// EnvVisionDetect, when set, runs TestBigQueryMLAnnotateImageDetections:
// its instance fetches MediaPipe's EfficientDet-Lite0 object detector
// (13.8 MB) and BlazeFace short-range face detector (0.2 MB) from
// storage.googleapis.com the first time it needs them.
const EnvVisionDetect = "CLOUDBURROW_TEST_VISION_DETECT"

// TestBigQueryMLAnnotateImageDetections (#1799): ML.ANNOTATE_IMAGE's
// FACE_DETECTION and OBJECT_LOCALIZATION through the official
// cloud.google.com/go/bigquery, storage and bigquery/connection/apiv1
// clients, answered by MediaPipe's BlazeFace and EfficientDet-Lite0 run
// locally (never Vision). The object table holds the scanned page and
// internal/tflitemodel's image_big.png, in which BlazeFace finds one face
// (score 0.566, as the unit test measured): its faceAnnotations entry has
// an fdBoundingPoly and a boundingPoly of four vertices, six landmarks
// starting with LEFT_EYE, its detectionConfidence, and joyLikelihood and
// headwearLikelihood UNKNOWN; the page has no face. Neither has a COCO
// object, so localizedObjectAnnotations is omitted, and the status is
// empty; an object that is not an image is "Bad image data.".
//
// covers: bigquery.jobs.query
func TestBigQueryMLAnnotateImageDetections(t *testing.T) {
	if os.Getenv(EnvVisionDetect) == "" {
		t.Skip("set " + EnvVisionDetect + " to run FACE_DETECTION and OBJECT_LOCALIZATION: the instance fetches MediaPipe's EfficientDet-Lite0 (13.8 MB) and BlazeFace (0.2 MB)")
	}
	h := New(t)
	h.Endpoint(EnvLocalAI)
	face, err := os.ReadFile("../../internal/tflitemodel/testdata/image_big.png")
	if err != nil {
		t.Fatal(err)
	}
	c, ds, id := visionObjectTable(t, h, map[string][]byte{"img/face.png": face})
	if err := mlRun(h, c, fmt.Sprintf("CREATE MODEL `%s.vision` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_VISION_V1')",
		ds, c.Project()+".us."+id)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_VISION_V1: %v", err)
	}
	rows := mlQuery(t, h, c, fmt.Sprintf("SELECT uri, ml_annotate_image_status AS status, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.faceAnnotations')) AS faces, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.faceAnnotations[0].fdBoundingPoly.vertices')) AS fd, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.faceAnnotations[0].boundingPoly.vertices')) AS bp, "+
		"ARRAY_LENGTH(JSON_QUERY_ARRAY(ml_annotate_image_result, '$.faceAnnotations[0].landmarks')) AS marks, "+
		"JSON_VALUE(ml_annotate_image_result, '$.faceAnnotations[0].landmarks[0].type') AS first, "+
		"LAX_FLOAT64(ml_annotate_image_result.faceAnnotations[0].detectionConfidence) AS confidence, "+
		"JSON_VALUE(ml_annotate_image_result, '$.faceAnnotations[0].joyLikelihood') AS joy, "+
		"JSON_VALUE(ml_annotate_image_result, '$.faceAnnotations[0].headwearLikelihood') AS headwear, "+
		"JSON_QUERY(ml_annotate_image_result, '$.localizedObjectAnnotations') AS objects "+
		"FROM ML.ANNOTATE_IMAGE(MODEL `%s.vision`, TABLE `%s.images`, STRUCT(['FACE_DETECTION', 'OBJECT_LOCALIZATION'] AS vision_features)) ORDER BY uri", ds, ds))
	if len(rows) != 3 || rows[0]["status"] != "Bad image data." {
		t.Fatalf("rows: %v", rows)
	}
	r := rows[1]
	conf, _ := r["confidence"].(float64)
	if r["uri"] == nil || !strings.HasSuffix(r["uri"].(string), "/img/face.png") || r["status"] != "" || r["faces"] != int64(1) ||
		r["fd"] != int64(4) || r["bp"] != int64(4) || r["marks"] != int64(6) || r["first"] != "LEFT_EYE" || conf < 0.56 || conf > 0.57 ||
		r["joy"] != "UNKNOWN" || r["headwear"] != "UNKNOWN" || r["objects"] != nil {
		t.Errorf("the face image: %v", r)
	}
	if r := rows[2]; r["status"] != "" || r["faces"] != nil || r["objects"] != nil {
		t.Errorf("the scanned page: %v", r)
	}
}

// TestBigQueryMLTranscribe (#1799): ML.TRANSCRIBE over a
// CLOUD_AI_SPEECH_TO_TEXT_V2 remote model and an object table of audio,
// through the official cloud.google.com/go/bigquery, storage and
// bigquery/connection/apiv1 clients. Each file is transcribed by the local
// Vertex AI endpoint's Speech-to-Text v2 recognize route with whisper.cpp
// (never Google): whisper.cpp's own sample, eleven seconds of John F.
// Kennedy's inaugural address as a WAV file, answers transcripts,
// ml_transcribe_result (results with alternatives, language_code and
// result_end_offset, metadata.total_billed_duration, and each word's
// offsets with enable_word_time_offsets) and an empty ml_transcribe_status;
// the same speech as a FLAC file (decoded locally since #1799) answers the
// same words, as do the same speech as Opus in Ogg (mono) and in WebM
// (stereo), decoded locally since #1799; an Ogg file that is not Opus and
// a text file are their rows' errors. transcript_normalization's entries
// rewrite the transcripts in order, case-insensitively unless
// case_sensitive, and an entry over the documented limits is refused.
// SEPARATE_RECOGNITION_PER_CHANNEL transcribes a stereo WAV's channels
// (JFK left, other speech right) apart, each result with its channel_tag.
// A model with SPEECH_RECOGNIZER, a recognizer made with the official
// cloud.google.com/go/speech client on the local endpoint, transcribes with
// no recognition_config (the recognizer's chirp and word offsets apply); a
// recognizer that does not exist is refused at CREATE MODEL, as is the
// option on another service type. A missing recognition_config, a
// model other than chirp, and a feature the supported languages table does
// not mark for chirp (profanity filter, word confidence, spoken emoji,
// adaptation, diarization: INVALID_ARGUMENT, #2127) are refused before
// anything is read; chirp's automatic punctuation in af-ZA is taken.
//
// The checks are two tests, each with its own connection, dataset, bucket
// and models, so that neither runs past what a CI part may take
// (docs/ci.md, "No job over 15 minutes"; as one test, ten transcriptions,
// they took up to 532 s in main run 47571039571): the formats, the
// recognizer and the refusals here (six transcriptions), and
// transcript_normalization, the channels and the spoken clip in
// TestBigQueryMLTranscribeChannelsAndNormalization (five, the WAV again
// for its transcript).
//
// covers: bigquery.jobs.query
func TestBigQueryMLTranscribe(t *testing.T) {
	wav, err := os.ReadFile("../../internal/speech/testdata/jfk.wav")
	if err != nil {
		t.Fatal(err)
	}
	flac, err := os.ReadFile("../../internal/speech/testdata/jfk.flac")
	if err != nil {
		t.Fatal(err)
	}
	oggOpus, err := os.ReadFile("../../internal/speech/testdata/jfk.opus")
	if err != nil {
		t.Fatal(err)
	}
	webmOpus, err := os.ReadFile("../../internal/speech/testdata/jfk-stereo.webm")
	if err != nil {
		t.Fatal(err)
	}
	m := newMLTranscribe1(t, "speech", map[string]mlTranscribe2Object{
		"audio/jfk.wav":   {"audio/wav", wav},
		"audio/jfk.flac":  {"audio/flac", flac},
		"audio/jfk.opus":  {"audio/ogg", oggOpus},
		"audio/jfk.webm":  {"audio/webm", webmOpus},
		"audio/song.ogg":  {"audio/ogg", []byte("OggS\x00\x02 not really")},
		"audio/notes.txt": {"text/plain", []byte("not audio at all")},
		"wav/jfk.wav":     {"audio/wav", wav},
	})
	h, c, ctx, ds, conn, run := m.h, m.c, m.ctx, m.ds, m.conn, m.run
	if err := run(fmt.Sprintf("CREATE MODEL `%s.refused` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_SPEECH_TO_TEXT_V2', "+
		"SPEECH_RECOGNIZER = 'projects/%s/locations/us/recognizers/none')", ds, conn, h.Project())); err == nil || !strings.Contains(err.Error(), "doesn't exist") {
		t.Errorf("SPEECH_RECOGNIZER of no recognizer: %v", err)
	}
	if err := run(fmt.Sprintf("CREATE MODEL `%s.refused` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_TRANSLATE_V3', "+
		"SPEECH_RECOGNIZER = 'projects/%s/locations/us/recognizers/none')", ds, conn, h.Project())); err == nil || !strings.Contains(err.Error(), "CLOUD_AI_SPEECH_TO_TEXT_V2") {
		t.Errorf("SPEECH_RECOGNIZER on a translation model: %v", err)
	}
	sg, _ := speechClients(t, h)
	rec := createRecognizer(t, h, sg, "projects/"+h.Project()+"/locations/us-central1", "bqml-jfk") // chirp's (#2127)
	if err := run(fmt.Sprintf("CREATE MODEL `%s.speech_rec` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_SPEECH_TO_TEXT_V2', "+
		"SPEECH_RECOGNIZER = '%s')", ds, conn, rec.GetName())); err != nil {
		t.Fatalf("CREATE MODEL with SPEECH_RECOGNIZER: %v", err)
	}
	if err := run(fmt.Sprintf("CREATE MODEL `%s.speech` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_SPEECH_TO_TEXT_V2')", ds, conn)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_SPEECH_TO_TEXT_V2: %v", err)
	}
	md, err := generatedBigQuery(t, h).Models.Get(c.Project(), ds, "speech").Context(ctx).Do()
	if err != nil {
		t.Fatalf("models.get: %v", err)
	}
	if md.RemoteModelInfo == nil || md.RemoteModelInfo.RemoteServiceType != "CLOUD_AI_SPEECH_TO_TEXT_V2" || md.RemoteModelInfo.Endpoint != "" {
		t.Errorf("remoteModelInfo: %+v", md.RemoteModelInfo)
	}

	rows := mlQueryIn(t, ctx, c, fmt.Sprintf("SELECT uri, content_type, transcripts, ml_transcribe_status AS status, "+
		"JSON_VALUE(ml_transcribe_result, '$.results[0].language_code') AS lang, "+
		"LAX_INT64(ml_transcribe_result.metadata.total_billed_duration.seconds) AS billed, "+
		"LAX_INT64(ml_transcribe_result.results[0].result_end_offset.seconds) AS end_s, "+
		"LAX_FLOAT64(ml_transcribe_result.results[0].alternatives[0].confidence) AS confidence, "+
		"JSON_VALUE(ml_transcribe_result, '$.results[0].alternatives[0].words[0].word') AS word, "+
		"LAX_INT64(ml_transcribe_result.results[0].alternatives[0].words[1].start_offset.nanos) AS word_nanos "+
		`FROM ML.TRANSCRIBE(MODEL `+"`%s.speech`, TABLE `%s.audio`"+`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", `+
		`"auto_decoding_config": {}, "features": {"enable_word_time_offsets": true}}')) ORDER BY uri`, ds, ds))
	if len(rows) != 6 {
		t.Fatalf("rows: %v", rows)
	}
	jfkFLAC, jfkOgg, jfk, jfkWebM, notes, song := rows[0], rows[1], rows[2], rows[3], rows[4], rows[5]
	text, _ := jfk["transcripts"].(string)
	confidence, _ := jfk["confidence"].(float64)
	if !strings.HasSuffix(fmt.Sprint(jfk["uri"]), "/audio/jfk.wav") || jfk["status"] != "" || jfk["content_type"] != "audio/wav" ||
		!strings.Contains(strings.ToLower(text), "ask not what your country can do for you") || jfk["lang"] != "en-us" ||
		jfk["billed"] != int64(11) || jfk["end_s"] != int64(11) || confidence <= 0 || confidence > 1 || jfk["word"] != "And" || jfk["word_nanos"] == nil {
		t.Errorf("jfk.wav row: %v", jfk)
	}
	if flacText, _ := jfkFLAC["transcripts"].(string); jfkFLAC["status"] != "" || flacText != text || jfkFLAC["billed"] != int64(11) {
		t.Errorf("jfk.flac row: %v", jfkFLAC)
	}
	for name, row := range map[string]map[string]bigquery.Value{"jfk.opus": jfkOgg, "jfk.webm": jfkWebM} {
		// Opus is lossy: whisper hears the same sentence, its words
		// within a word or two of the WAV's.
		opusText, _ := row["transcripts"].(string)
		if row["status"] != "" || row["billed"] != int64(11) || row["lang"] != "en-us" ||
			!strings.Contains(strings.ToLower(opusText), "ask not what your country can do for you") {
			t.Errorf("%s row: %v", name, row)
		}
	}
	if status, _ := song["status"].(string); !strings.Contains(status, "INVALID_ARGUMENT") || song["transcripts"] != nil {
		t.Errorf("not-Opus Ogg row: %v", song)
	}
	if status, _ := notes["status"].(string); !strings.Contains(status, "INVALID_ARGUMENT") || notes["transcripts"] != nil {
		t.Errorf("text row: %v", notes)
	}

	recRows := mlQueryIn(t, ctx, c, fmt.Sprintf("SELECT uri, transcripts, ml_transcribe_status AS status, "+
		"LAX_INT64(ml_transcribe_result.results[0].alternatives[0].words[1].start_offset.nanos) AS word_nanos "+
		"FROM ML.TRANSCRIBE(MODEL `%s.speech_rec`, TABLE `%s.wav`)", ds, ds))
	if len(recRows) != 1 || !strings.HasSuffix(fmt.Sprint(recRows[0]["uri"]), "/wav/jfk.wav") || recRows[0]["status"] != "" || recRows[0]["transcripts"] != text || recRows[0]["word_nanos"] == nil {
		t.Errorf("ML.TRANSCRIBE with the recognizer: %v", recRows)
	}

	for cfg, want := range map[string]string{
		"": "requires recognition_config",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "long", "auto_decoding_config": {}}')`:                                                                                               "chirp",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", "auto_decoding_config": {}, "features": {"diarization_config": {}}}')`:                                                      "does not support feature: features.diarizationConfig",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", "auto_decoding_config": {}, "features": {"profanity_filter": true}}')`:                                                      "does not support feature: features.profanityFilter",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", "auto_decoding_config": {}, "features": {"enable_word_confidence": true}}')`:                                                "features.enableWordConfidence",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", "auto_decoding_config": {}, "features": {"enable_spoken_emojis": true}}')`:                                                  "features.enableSpokenEmojis",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", "auto_decoding_config": {}, "adaptation": {"phrase_sets": [{"inline_phrase_set": {"phrases": [{"value": "Kennedy"}]}}]}}')`: "does not support feature: adaptation",
		`, recognition_config => (JSON '{"language_codes": ["af-ZA"], "model": "chirp", "auto_decoding_config": {}, "features": {"enable_automatic_punctuation": true}}')`:                                          "",
		`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", "auto_decoding_config": {}, "transcript_normalization": {"entries": [{"replace": "x"}]}}')`:                                 "search is empty",
	} {
		// The one-clip wav table: the refusals come before any object is
		// read, and the accepted af-ZA case transcribed audio's four clips,
		// which took the test past its 10 minutes (main run 45047408927).
		err := run(fmt.Sprintf("SELECT * FROM ML.TRANSCRIBE(MODEL `%s.speech`, TABLE `%s.wav`%s)", ds, ds, cfg))
		if want == "" {
			if err != nil {
				t.Errorf("ML.TRANSCRIBE%s: %v", cfg, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ML.TRANSCRIBE%s: %v, want %q", cfg, err, want)
		}
	}
}

// TestBigQueryMLTranscribeChannelsAndNormalization (#1799): as
// TestBigQueryMLTranscribe describes, on JFK's WAV, a stereo WAV and the
// spoken clip: transcript_normalization's entries rewrite the WAV's
// transcript, SEPARATE_RECOGNITION_PER_CHANNEL transcribes the stereo
// WAV's channels apart, and chirp keeps the spoken clip's words.
//
// covers: bigquery.jobs.query
func TestBigQueryMLTranscribeChannelsAndNormalization(t *testing.T) {
	wav, err := os.ReadFile("../../internal/speech/testdata/jfk.wav")
	if err != nil {
		t.Fatal(err)
	}
	spoken, err := os.ReadFile("../../internal/speech/testdata/spoken.wav")
	if err != nil {
		t.Fatal(err)
	}
	m := newMLTranscribe1(t, "speechb", map[string]mlTranscribe2Object{
		"stereo/call.wav": {"audio/wav", stereoCall(t)},
		"wav/jfk.wav":     {"audio/wav", wav},
		"spoken/clip.wav": {"audio/wav", spoken},
	})
	c, ctx, ds, run := m.c, m.ctx, m.ds, m.run
	if err := run(fmt.Sprintf("CREATE MODEL `%s.speech` REMOTE WITH CONNECTION `%s` OPTIONS(REMOTE_SERVICE_TYPE = 'CLOUD_AI_SPEECH_TO_TEXT_V2')", ds, m.conn)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_SPEECH_TO_TEXT_V2: %v", err)
	}
	// The WAV's transcript, which TestBigQueryMLTranscribe checks.
	wavRows := mlQueryIn(t, ctx, c, fmt.Sprintf("SELECT transcripts, ml_transcribe_status AS status "+
		`FROM ML.TRANSCRIBE(MODEL `+"`%s.speech`, TABLE `%s.wav`"+`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", `+
		`"auto_decoding_config": {}}'))`, ds, ds))
	if len(wavRows) != 1 || wavRows[0]["status"] != "" {
		t.Fatalf("wav rows: %v", wavRows)
	}
	text, _ := wavRows[0]["transcripts"].(string)
	if !strings.Contains(strings.ToLower(text), "ask not what your country can do for you") {
		t.Fatalf("jfk.wav's transcript: %q", text)
	}

	normRows := mlQueryIn(t, ctx, c, fmt.Sprintf("SELECT transcripts, ml_transcribe_status AS status, "+
		"JSON_VALUE(ml_transcribe_result, '$.results[0].alternatives[0].transcript') AS first "+
		`FROM ML.TRANSCRIBE(MODEL `+"`%s.speech`, TABLE `%s.wav`"+`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", `+
		`"auto_decoding_config": {}, "transcript_normalization": {"entries": [{"search": "COUNTRY", "replace": "nation"}, `+
		`{"search": "your country", "replace": "never matched"}, {"search": "Ask", "replace": "ASK", "case_sensitive": true}]}}'))`, ds, ds))
	wantNorm := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(text, "country", "nation"), "Country", "nation"), "Ask", "ASK")
	if len(normRows) != 1 || normRows[0]["status"] != "" || normRows[0]["transcripts"] != wantNorm ||
		strings.Contains(strings.ToLower(fmt.Sprint(normRows[0]["first"])), "country") || !strings.Contains(wantNorm, "nation") {
		t.Errorf("transcript_normalization: %v, want %q", normRows, wantNorm)
	}

	// SEPARATE_RECOGNITION_PER_CHANNEL (#1799): JFK on the left channel,
	// the adaptation sample on the right, each transcribed on its own and
	// tagged with its channel; the billed duration counts both channels.
	chRows := mlQueryIn(t, ctx, c, fmt.Sprintf("SELECT transcripts, ml_transcribe_status AS status, TO_JSON_STRING(ml_transcribe_result) AS result "+
		`FROM ML.TRANSCRIBE(MODEL `+"`%s.speech`, TABLE `%s.stereo`"+`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", `+
		`"auto_decoding_config": {}, "features": {"multi_channel_mode": "SEPARATE_RECOGNITION_PER_CHANNEL"}}'))`, ds, ds))
	if len(chRows) != 1 || chRows[0]["status"] != "" {
		t.Fatalf("per-channel rows: %v", chRows)
	}
	var chResult struct {
		Results []struct {
			ChannelTag   int `json:"channel_tag"`
			Alternatives []struct {
				Transcript string `json:"transcript"`
			} `json:"alternatives"`
		} `json:"results"`
		Metadata struct {
			TotalBilledDuration struct {
				Seconds int `json:"seconds"`
			} `json:"total_billed_duration"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(fmt.Sprint(chRows[0]["result"])), &chResult); err != nil {
		t.Fatalf("per-channel result: %v", err)
	}
	byChannel := map[int]string{}
	for _, r := range chResult.Results {
		if len(r.Alternatives) > 0 {
			byChannel[r.ChannelTag] += strings.ToLower(r.Alternatives[0].Transcript) + " "
		}
	}
	if len(byChannel) != 2 || !strings.Contains(byChannel[1], "ask not what your country can do for you") || strings.Contains(byChannel[1], "station") ||
		!strings.Contains(byChannel[2], "station") || strings.Contains(byChannel[2], "country") || chResult.Metadata.TotalBilledDuration.Seconds != 22 {
		t.Errorf("per-channel result: channels %v, billed %d s", byChannel, chResult.Metadata.TotalBilledDuration.Seconds)
	}
	if text, _ := chRows[0]["transcripts"].(string); !strings.Contains(strings.ToLower(text), "station") || !strings.Contains(strings.ToLower(text), "country") {
		t.Errorf("per-channel transcripts: %q", text)
	}

	// The spoken clip ("Hello comma this shit is great exclamation mark
	// thumbs up") as chirp reads it: chirp takes no profanity filter nor
	// spoken punctuation or emojis (the supported languages table, #2127),
	// so its words stay.
	spRows := mlQueryIn(t, ctx, c, fmt.Sprintf("SELECT transcripts, ml_transcribe_status AS status "+
		`FROM ML.TRANSCRIBE(MODEL `+"`%s.speech`, TABLE `%s.spoken`"+`, recognition_config => (JSON '{"language_codes": ["en-US"], "model": "chirp", `+
		`"auto_decoding_config": {}}'))`, ds, ds))
	if len(spRows) != 1 || spRows[0]["status"] != "" {
		t.Fatalf("spoken rows: %v", spRows)
	}
	if text, _ := spRows[0]["transcripts"].(string); !strings.Contains(strings.ToLower(text), "shit") || !strings.Contains(strings.ToLower(text), "exclamation") {
		t.Errorf("spoken clip on chirp: %q", text)
	}
}

// newMLTranscribe1 is TestBigQueryMLTranscribe's and
// TestBigQueryMLTranscribeChannelsAndNormalization's setup: a
// CLOUD_RESOURCE connection granted the remote model's roles, a dataset,
// a bucket of the test's objects the connection may read, and an object
// table of each prefix, all named for suffix.
func newMLTranscribe1(t *testing.T, suffix string, objects map[string]mlTranscribe2Object) *mlTranscribe1 {
	t.Helper()
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c, project := bigqueryClient(t, h)
	cc, _ := remoteConnectionClient(t, h)
	sc := storageClient(t, h)
	// Whisper transcriptions of every row with local whisper: more than h.Context()'s minute
	// on a 4-vCPU runner (main run 44709318191 timed out at 60s). The
	// queries run in it too, through mlQueryIn and mlRunIn: with
	// mlQuery's h.Context() the ML.TRANSCRIBE query still ended at 60s
	// (main run 44774469756).
	// Ended by t.Cleanup, registered first so it runs last, after the
	// test's own cleanups that still use ctx.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	under := strings.ReplaceAll(h.Project(), "-", "_")
	id := under + "_" + suffix
	cn, err := cc.CreateConnection(ctx, &connectionpb.CreateConnectionRequest{Parent: "projects/" + project + "/locations/us", ConnectionId: id,
		Connection: &connectionpb.Connection{Properties: &connectionpb.Connection_CloudResource{CloudResource: &connectionpb.CloudResourceProperties{}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	t.Cleanup(func() { _ = cc.DeleteConnection(ctx, &connectionpb.DeleteConnectionRequest{Name: cn.Name}) })
	grantRemoteModel(t, h, cc, project, cn)
	m := &mlTranscribe1{h: h, c: c, ctx: ctx, conn: project + ".us." + id, ds: "compat_" + suffix + "_" + under}
	if err := c.Dataset(m.ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("Dataset.Create: %v", err)
	}
	t.Cleanup(func() { _ = c.Dataset(m.ds).DeleteWithContents(ctx) })
	bh := sc.Bucket(strings.ReplaceAll(h.Project(), "_", "-") + "-" + suffix)
	if err := bh.Create(ctx, h.Project(), nil); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	t.Cleanup(func() { emptyAndDelete(ctx, bh) })
	tables := map[string]bool{}
	for name, o := range objects {
		w := bh.Object(name).NewWriter(ctx)
		w.ContentType = o.ct
		if _, err := w.Write(o.data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		tables[name[:strings.Index(name, "/")]] = true
	}
	pol, err := bh.IAM().Policy(ctx)
	if err != nil {
		t.Fatalf("bucket IAM Policy: %v", err)
	}
	pol.Add("serviceAccount:"+cn.GetCloudResource().GetServiceAccountId(), iam.RoleName("roles/storage.objectViewer"))
	if err := bh.IAM().SetPolicy(ctx, pol); err != nil {
		t.Fatalf("bucket IAM SetPolicy: %v", err)
	}
	// The WAV has a table of its own, for the queries that read one row.
	// ML.TRANSCRIBE transcribes every object of its TABLE before a WHERE
	// sees them: over audio, a WHERE uri LIKE '%.wav' still transcribed all
	// four files and dropped three, six clips of the fourteen that took the
	// test past its ten minutes at about 50 s a clip in main run
	// 44830404935 (#2080).
	for tbl := range tables {
		if err := m.run(fmt.Sprintf("CREATE EXTERNAL TABLE `%s.%s` WITH CONNECTION `%s` OPTIONS(object_metadata = 'SIMPLE', uris = ['gs://%s/%s/*'])",
			m.ds, tbl, m.conn, bh.BucketName(), tbl)); err != nil {
			t.Fatalf("CREATE EXTERNAL TABLE %s: %v", tbl, err)
		}
	}
	return m
}

// mlTranscribe1 is newMLTranscribe1's setup.
type mlTranscribe1 struct {
	h        *Harness
	c        *bigquery.Client
	ctx      context.Context
	conn, ds string
}

func (m *mlTranscribe1) run(sql string) error { return mlRunIn(m.ctx, m.c, sql) }

// TestBigQueryMLTranslate (#1799): ML.TRANSLATE over a
// CLOUD_AI_TRANSLATE_V3 remote model, through the official
// cloud.google.com/go/bigquery and bigquery/connection/apiv1 clients and
// the generated bigquery/v2. Each distinct text_content is sent to the
// local Vertex AI endpoint's Translation v3 route (never Google):
// DETECT_LANGUAGE answers ml_translate_result.languages[0] from MediaPipe's
// Language Detector (fr, de, ja for the three sentences) with an empty
// ml_translate_status, over a TABLE and over a query that aliases
// text_content; a NULL text has no result. TRANSLATE_TEXT runs the
// instance's local Gemma model: with one, the page's sample shape
// (glossary_translations, translation_memory_translations, and
// translations[0] with detected_language_code and translated_text) for the
// three sentences into en and es, a NULL text with no result; each
// translation is one line with no preamble, carries its sentence's meaning
// (en: "hello", "good morning", "weather"...; es: the detector reads it as
// es), and a second run answers the same words; with none (an instance
// without --local-ai-model), 501. An invalid target language is the row's
// INVALID_ARGUMENT; a missing target, a bad mode, an unknown option, an
// input without text_content and another function of the model are
// refused before anything is sent.
//
// covers: bigquery.jobs.query
func TestBigQueryMLTranslate(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c, project := bigqueryClient(t, h)
	cc, _ := remoteConnectionClient(t, h)
	ctx := h.Context()
	id := strings.ReplaceAll(h.Project(), "-", "_") + "_translate"
	cn, err := cc.CreateConnection(ctx, &connectionpb.CreateConnectionRequest{Parent: "projects/" + project + "/locations/us", ConnectionId: id,
		Connection: &connectionpb.Connection{Properties: &connectionpb.Connection_CloudResource{CloudResource: &connectionpb.CloudResourceProperties{}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	t.Cleanup(func() { _ = cc.DeleteConnection(ctx, &connectionpb.DeleteConnectionRequest{Name: cn.Name}) })
	grantRemoteModel(t, h, cc, project, cn)
	conn := project + ".us." + id

	ds := "compat_translate_" + strings.ReplaceAll(h.Project(), "-", "_")
	if err := c.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("Dataset.Create: %v", err)
	}
	t.Cleanup(func() { _ = c.Dataset(ds).DeleteWithContents(ctx) })
	run := func(sql string) error { return mlRun(h, c, sql) }
	if err := run(fmt.Sprintf("CREATE TABLE `%s.texts` AS SELECT 1 AS id, 'Bonjour tout le monde, comment allez-vous ?' AS text_content UNION ALL "+
		"SELECT 2, 'Guten Morgen, wie geht es dir heute?' UNION ALL SELECT 3, 'こんにちは、今日はいい天気ですね。' UNION ALL SELECT 4, CAST(NULL AS STRING)", ds)); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := run(fmt.Sprintf("CREATE TABLE `%s.comments` AS SELECT 'Hola, ¿cómo estás?' AS comment", ds)); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := run(fmt.Sprintf("CREATE MODEL `%s.translate` REMOTE WITH CONNECTION `%s` OPTIONS(remote_service_type = 'cloud_ai_translate_v3')", ds, conn)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_TRANSLATE_V3: %v", err)
	}
	md, err := generatedBigQuery(t, h).Models.Get(c.Project(), ds, "translate").Context(ctx).Do()
	if err != nil {
		t.Fatalf("models.get: %v", err)
	}
	if md.RemoteModelInfo == nil || md.RemoteModelInfo.RemoteServiceType != "CLOUD_AI_TRANSLATE_V3" || md.RemoteModelInfo.Endpoint != "" {
		t.Errorf("remoteModelInfo: %+v", md.RemoteModelInfo)
	}

	rows := mlQuery(t, h, c, fmt.Sprintf("SELECT id, JSON_VALUE(ml_translate_result, '$.languages[0].language_code') AS code, "+
		"FLOAT64(ml_translate_result.languages[0].confidence) AS confidence, ml_translate_status AS status FROM ML.TRANSLATE(MODEL `%s.translate`, "+
		"TABLE `%s.texts`, STRUCT('DETECT_LANGUAGE' AS translate_mode)) ORDER BY id", ds, ds))
	if len(rows) != 4 {
		t.Fatalf("DETECT_LANGUAGE rows: %v", rows)
	}
	for i, want := range []string{"fr", "de", "ja"} {
		r := rows[i]
		if r["code"] != want || r["status"] != "" {
			t.Errorf("DETECT_LANGUAGE row %d: %v", i+1, r)
		}
		if p, _ := r["confidence"].(float64); p < 0.5 || p > 1 {
			t.Errorf("DETECT_LANGUAGE confidence %d: %v", i+1, r)
		}
	}
	if rows[3]["code"] != nil || rows[3]["status"] != nil {
		t.Errorf("a NULL text: %v", rows[3])
	}
	rows = mlQuery(t, h, c, fmt.Sprintf("SELECT * FROM ML.TRANSLATE(MODEL `%s.translate`, (SELECT comment AS text_content FROM `%s.comments`), "+
		"STRUCT('detect_language' AS translate_mode))", ds, ds))
	if len(rows) != 1 || rows[0]["text_content"] != "Hola, ¿cómo estás?" || rows[0]["ml_translate_status"] != "" ||
		!strings.Contains(fmt.Sprint(rows[0]["ml_translate_result"]), `"language_code":"es"`) {
		t.Errorf("a query input: %v", rows)
	}

	q := fmt.Sprintf("SELECT * FROM ML.TRANSLATE(MODEL `%s.translate`, TABLE `%s.texts`, STRUCT('translate_text' AS translate_mode, 'en' AS target_language_code)) ORDER BY id", ds, ds)
	if err := run(q); err != nil {
		if !strings.Contains(err.Error(), "Not implemented here") || !strings.Contains(err.Error(), "no local generation model") {
			t.Errorf("TRANSLATE_TEXT without a local model: %v", err)
		}
		t.Logf("TRANSLATE_TEXT: this instance has no local generation model: %v", err)
	} else {
		translate := func(target string) []map[string]bigquery.Value {
			rows := mlQuery(t, h, c, fmt.Sprintf("SELECT id, TO_JSON_STRING(ml_translate_result) AS result, ml_translate_status AS status, "+
				"STRING(ml_translate_result.translations[0].detected_language_code) AS detected, STRING(ml_translate_result.translations[0].translated_text) AS text "+
				"FROM ML.TRANSLATE(MODEL `%s.translate`, TABLE `%s.texts`, STRUCT('translate_text' AS translate_mode, '%s' AS target_language_code)) ORDER BY id", ds, ds, target))
			if len(rows) != 4 {
				t.Fatalf("TRANSLATE_TEXT %s rows: %v", target, rows)
			}
			if r := rows[3]; (r["result"] != nil && r["result"] != "null") || r["status"] != nil || r["text"] != nil {
				t.Errorf("TRANSLATE_TEXT %s, a NULL text: %v", target, rows[3])
			}
			for i, want := range []string{"fr", "de", "ja"} {
				r := rows[i]
				res := fmt.Sprint(r["result"])
				if r["status"] != "" || r["detected"] != want || strings.TrimSpace(fmt.Sprint(r["text"])) == "" ||
					!strings.Contains(res, `"glossary_translations":[]`) || !strings.Contains(res, `"translation_memory_translations":[]`) {
					t.Errorf("TRANSLATE_TEXT %s row %d: %v", target, i+1, r)
				}
				// The translation alone, as Translation answers it: one
				// line, no preamble, quotes or commentary around it.
				if s := fmt.Sprint(r["text"]); strings.ContainsAny(s, "\n\"“”*") || strings.Contains(strings.ToLower(s), "translat") {
					t.Errorf("TRANSLATE_TEXT %s row %d has more than the translation: %q", target, i+1, s)
				}
			}
			return rows
		}
		en := translate("en")
		// The words are Gemma's, not NMT's: what is asserted is the meaning
		// each sentence must carry, in English.
		for i, words := range [][]string{{"hello", "how are you"}, {"good morning", "how are you", "today"}, {"hello", "weather", "today"}} {
			s := strings.ToLower(fmt.Sprint(en[i]["text"]))
			for _, w := range words {
				if !strings.Contains(s, w) {
					t.Errorf("TRANSLATE_TEXT en row %d %q lacks %q", i+1, s, w)
				}
			}
			t.Logf("translation to en (row %d): %v", i+1, en[i]["text"])
		}
		// Temperature 0 and top-k 1: a second run answers the same words,
		// as Translation does.
		for i, r := range translate("en")[:3] {
			if r["text"] != en[i]["text"] {
				t.Errorf("TRANSLATE_TEXT is not deterministic, row %d: %q then %q", i+1, en[i]["text"], r["text"])
			}
		}
		// Another target: the detector reads each Spanish translation as
		// Spanish.
		es := translate("es")
		var lits []string
		for i, r := range es[:3] {
			t.Logf("translation to es (row %d): %v", i+1, r["text"])
			lits = append(lits, fmt.Sprintf("SELECT %d AS id, '%s' AS text_content", i+1,
				strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(fmt.Sprint(r["text"]))))
		}
		rows = mlQuery(t, h, c, fmt.Sprintf("SELECT id, JSON_VALUE(ml_translate_result, '$.languages[0].language_code') AS code FROM ML.TRANSLATE(MODEL `%s.translate`, "+
			"(%s), STRUCT('DETECT_LANGUAGE' AS translate_mode)) ORDER BY id", ds, strings.Join(lits, " UNION ALL ")))
		if len(rows) != 3 {
			t.Fatalf("DETECT_LANGUAGE of the Spanish translations: %v", rows)
		}
		for i, r := range rows {
			if r["code"] != "es" {
				t.Errorf("translation to es, row %d, detected as %v: %q", i+1, r["code"], es[i]["text"])
			}
		}
	}
	rows = mlQuery(t, h, c, fmt.Sprintf("SELECT ml_translate_result AS result, ml_translate_status AS status FROM ML.TRANSLATE(MODEL `%s.translate`, "+
		"(SELECT 'hello' AS text_content), STRUCT('TRANSLATE_TEXT' AS translate_mode, 'xx-nope' AS target_language_code))", ds))
	if len(rows) != 1 || rows[0]["result"] != nil || !strings.Contains(fmt.Sprint(rows[0]["status"]), "INVALID_ARGUMENT") {
		t.Errorf("an invalid target language: %v", rows)
	}

	for name, sql := range map[string]string{
		"no target":       "TABLE `%[1]s.texts`, STRUCT('TRANSLATE_TEXT' AS translate_mode)",
		"bad mode":        "TABLE `%[1]s.texts`, STRUCT('ROMANIZE' AS translate_mode)",
		"no mode":         "TABLE `%[1]s.texts`, STRUCT('en' AS target_language_code)",
		"unknown option":  "TABLE `%[1]s.texts`, STRUCT('DETECT_LANGUAGE' AS translate_mode, 1 AS glossary)",
		"no text_content": "TABLE `%[1]s.comments`, STRUCT('DETECT_LANGUAGE' AS translate_mode)",
	} {
		err := run(fmt.Sprintf("SELECT * FROM ML.TRANSLATE(MODEL `%[1]s.translate`, "+sql+")", ds))
		if err == nil || !strings.Contains(err.Error(), "400") && !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := run(fmt.Sprintf("SELECT * FROM ML.ANNOTATE_IMAGE(MODEL `%s.translate`, TABLE `%s.texts`, STRUCT(['TEXT_DETECTION'] AS vision_features))", ds, ds)); err == nil ||
		!strings.Contains(err.Error(), "ML.TRANSLATE") {
		t.Errorf("ML.ANNOTATE_IMAGE of the translation model: %v", err)
	}
}

// TestBigQueryMLUnderstandText (#1799): ML.UNDERSTAND_TEXT over a
// CLOUD_AI_NATURAL_LANGUAGE_V1 remote model, through the official
// cloud.google.com/go/bigquery and bigquery/connection/apiv1 clients and
// the generated bigquery/v2. Each distinct text_content is sent to the
// local Vertex AI endpoint's Natural Language v1 route (never Google),
// which asks the instance's local Gemma model under a JSON schema, greedily.
// With a local model: ANALYZE_SENTIMENT answers document_sentiment,
// language and sentences (begin_offset -1, as the tutorial shows it) with
// the review's polarity; ANALYZE_ENTITIES names entities whose mentions are
// in the text, with salience summing to 1; ANALYZE_ENTITY_SENTIMENT adds
// each entity's sentiment; CLASSIFY_TEXT answers the BigQuery page's
// example sentence with a Version 1 content category under
// /Arts & Entertainment, and a text under twenty tokens is the row's
// INVALID_ARGUMENT; flatten_json_output TRUE answers the page's columns;
// encoding_type UTF8 answers byte offsets; a second run answers the same
// JSON; a NULL text has no result. Without one (an instance without
// --local-ai-model), 501. ANALYZE_SYNTAX runs SyntaxNet's Parsey McParseface
// locally either way and answers analyzing-syntax's sample tokens; an
// undocumented option (MODERATE_TEXT), encoding_type with CLASSIFY_TEXT, an
// input without text_content and another function of the model are
// refused before anything is sent.
//
// covers: bigquery.jobs.query, bigquery.models.get
func TestBigQueryMLUnderstandText(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c, project := bigqueryClient(t, h)
	cc, _ := remoteConnectionClient(t, h)
	ctx := h.Context()
	id := strings.ReplaceAll(h.Project(), "-", "_") + "_nl"
	cn, err := cc.CreateConnection(ctx, &connectionpb.CreateConnectionRequest{Parent: "projects/" + project + "/locations/us", ConnectionId: id,
		Connection: &connectionpb.Connection{Properties: &connectionpb.Connection_CloudResource{CloudResource: &connectionpb.CloudResourceProperties{}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	t.Cleanup(func() { _ = cc.DeleteConnection(ctx, &connectionpb.DeleteConnectionRequest{Name: cn.Name}) })
	grantRemoteModel(t, h, cc, project, cn)
	conn := project + ".us." + id

	ds := "compat_nl_" + strings.ReplaceAll(h.Project(), "-", "_")
	if err := c.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("Dataset.Create: %v", err)
	}
	t.Cleanup(func() { _ = c.Dataset(ds).DeleteWithContents(ctx) })
	run := func(sql string) error { return mlRun(h, c, sql) }
	const tv = "That actor on TV makes movies in Hollywood and also stars in a variety of popular new TV shows."
	if err := run(fmt.Sprintf("CREATE TABLE `%s.reviews` AS SELECT 1 AS id, 'This movie is amazing. The acting was wonderful and I loved every minute.' AS text_content UNION ALL "+
		"SELECT 2, 'The film was a boring, terrible waste of time. I hated it.' UNION ALL SELECT 3, '%s' UNION ALL SELECT 4, CAST(NULL AS STRING)", ds, tv)); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := run(fmt.Sprintf("CREATE TABLE `%s.comments` AS SELECT 'Sundar Pichai is the CEO of Google, which is based in Mountain View, California.' AS comment", ds)); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := run(fmt.Sprintf("CREATE OR REPLACE MODEL `%s.nl` REMOTE WITH CONNECTION `%s` OPTIONS(remote_service_type = 'cloud_ai_natural_language_v1')", ds, conn)); err != nil {
		t.Fatalf("CREATE MODEL CLOUD_AI_NATURAL_LANGUAGE_V1: %v", err)
	}
	md, err := generatedBigQuery(t, h).Models.Get(c.Project(), ds, "nl").Context(ctx).Do()
	if err != nil {
		t.Fatalf("models.get: %v", err)
	}
	if md.RemoteModelInfo == nil || md.RemoteModelInfo.RemoteServiceType != "CLOUD_AI_NATURAL_LANGUAGE_V1" || md.RemoteModelInfo.Endpoint != "" {
		t.Errorf("remoteModelInfo: %+v", md.RemoteModelInfo)
	}
	understand := func(option, input, extra string) []map[string]bigquery.Value {
		return mlQuery(t, h, c, fmt.Sprintf("SELECT * EXCEPT (ml_understand_text_result), TO_JSON_STRING(ml_understand_text_result) AS result "+
			"FROM ML.UNDERSTAND_TEXT(MODEL `%s.nl`, %s, STRUCT('%s' AS nlu_option%s))", ds, input, option, extra))
	}

	q := fmt.Sprintf("SELECT * FROM ML.UNDERSTAND_TEXT(MODEL `%s.nl`, TABLE `%s.reviews`, STRUCT('ANALYZE_SENTIMENT' AS nlu_option))", ds, ds)
	if err := run(q); err != nil {
		if !strings.Contains(err.Error(), "Not implemented here") || !strings.Contains(err.Error(), "no local generation model") {
			t.Errorf("ANALYZE_SENTIMENT without a local model: %v", err)
		}
		t.Logf("ANALYZE_SENTIMENT: this instance has no local generation model: %v", err)
	} else {
		byID := func(rows []map[string]bigquery.Value) map[int64]map[string]any {
			out := map[int64]map[string]any{}
			for _, r := range rows {
				var m map[string]any
				if s, ok := r["result"].(string); ok {
					_ = json.Unmarshal([]byte(s), &m)
				}
				if r["ml_understand_text_status"] != nil && r["ml_understand_text_status"] != "" {
					m = map[string]any{"status": r["ml_understand_text_status"]}
				}
				out[r["id"].(int64)] = m
			}
			return out
		}
		sentiment := understand("analyze_sentiment", "TABLE `"+ds+".reviews`", "")
		s := byID(sentiment)
		if len(sentiment) != 4 || s[4] != nil {
			t.Fatalf("ANALYZE_SENTIMENT rows: %v", sentiment)
		}
		for id, sign := range map[int64]float64{1: 1, 2: -1} {
			r := s[id]
			b, _ := json.Marshal(r)
			t.Logf("ANALYZE_SENTIMENT row %d: %s", id, b)
			doc, _ := r["document_sentiment"].(map[string]any)
			score, _ := doc["score"].(float64)
			sents, _ := r["sentences"].([]any)
			if r["language"] != "en" || score*sign < 0.3 || len(sents) != 2 {
				t.Errorf("ANALYZE_SENTIMENT row %d: %s", id, b)
				continue
			}
			if txt := sents[0].(map[string]any)["text"].(map[string]any); txt["begin_offset"] != -1.0 || txt["content"] == "" {
				t.Errorf("ANALYZE_SENTIMENT row %d sentence: %v", id, txt)
			}
		}
		// Greedy decoding: a second run answers the same JSON.
		again := byID(understand("ANALYZE_SENTIMENT", "TABLE `"+ds+".reviews`", ""))
		for id := range s {
			a, _ := json.Marshal(s[id])
			b, _ := json.Marshal(again[id])
			if string(a) != string(b) {
				t.Errorf("ANALYZE_SENTIMENT is not deterministic, row %d: %s then %s", id, a, b)
			}
		}

		input := "(SELECT 1 AS id, comment AS text_content FROM `" + ds + ".comments`)"
		const text = "Sundar Pichai is the CEO of Google, which is based in Mountain View, California."
		for _, option := range []string{"ANALYZE_ENTITIES", "ANALYZE_ENTITY_SENTIMENT"} {
			rows := understand(option, input, ", 'UTF8' AS encoding_type")
			if len(rows) != 1 || rows[0]["ml_understand_text_status"] != "" {
				t.Fatalf("%s: %v", option, rows)
			}
			t.Logf("%s: %v", option, rows[0]["result"])
			var res struct {
				Entities []struct {
					Name      string          `json:"name"`
					Type      string          `json:"type"`
					Salience  float64         `json:"salience"`
					Sentiment json.RawMessage `json:"sentiment"`
					Mentions  []struct {
						Text struct {
							Content     string `json:"content"`
							BeginOffset int    `json:"begin_offset"`
						} `json:"text"`
						Type string `json:"type"`
					} `json:"mentions"`
				} `json:"entities"`
				Language string `json:"language"`
			}
			if err := json.Unmarshal([]byte(rows[0]["result"].(string)), &res); err != nil || res.Language != "en" || len(res.Entities) < 2 {
				t.Fatalf("%s: %v %v", option, err, rows[0]["result"])
			}
			var sum float64
			names := map[string]string{}
			for _, e := range res.Entities {
				sum += e.Salience
				names[e.Name] = e.Type
				if option == "ANALYZE_ENTITY_SENTIMENT" && len(e.Sentiment) == 0 {
					t.Errorf("%s: %s has no sentiment", option, e.Name)
				}
				for _, m := range e.Mentions {
					if o := m.Text.BeginOffset; o < 0 || o+len(m.Text.Content) > len(text) || text[o:o+len(m.Text.Content)] != m.Text.Content {
						t.Errorf("%s: mention %q at %d is not in the text", option, m.Text.Content, o)
					}
				}
			}
			if sum < 0.99 || sum > 1.01 || names["Google"] != "ORGANIZATION" || names["Sundar Pichai"] != "PERSON" {
				t.Errorf("%s: %v (salience %g)", option, names, sum)
			}
		}

		cls := understand("CLASSIFY_TEXT", "TABLE `"+ds+".reviews`", "")
		k := byID(cls)
		b, _ := json.Marshal(k[3])
		t.Logf("CLASSIFY_TEXT of the page's example: %s", b)
		cats, _ := k[3]["categories"].([]any)
		if len(cats) == 0 || !strings.HasPrefix(fmt.Sprint(cats[0].(map[string]any)["name"]), "/Arts & Entertainment") {
			t.Errorf("CLASSIFY_TEXT row 3: %s", b)
		}
		if st := fmt.Sprint(k[1]["status"]); !strings.Contains(st, "too few tokens") {
			t.Errorf("CLASSIFY_TEXT of 14 tokens: %v", k[1])
		}
		flat := mlQuery(t, h, c, fmt.Sprintf("SELECT id, TO_JSON_STRING(categories) AS categories, ml_understand_text_status AS status FROM ML.UNDERSTAND_TEXT(MODEL `%s.nl`, "+
			"TABLE `%s.reviews`, STRUCT('classify_text' AS nlu_option, TRUE AS flatten_json_output)) WHERE id = 3", ds, ds))
		if len(flat) != 1 || flat[0]["status"] != "" || !strings.Contains(fmt.Sprint(flat[0]["categories"]), "/Arts & Entertainment") {
			t.Errorf("CLASSIFY_TEXT flattened: %v", flat)
		}
		flat = mlQuery(t, h, c, fmt.Sprintf("SELECT language, TO_JSON_STRING(sentiment) AS sentiment, TO_JSON_STRING(sentences) AS sentences FROM ML.UNDERSTAND_TEXT(MODEL `%s.nl`, "+
			"TABLE `%s.reviews`, STRUCT('ANALYZE_SENTIMENT' AS nlu_option, TRUE AS flatten_json_output)) WHERE id = 1", ds, ds))
		if len(flat) != 1 || flat[0]["language"] != "en" || !strings.Contains(fmt.Sprint(flat[0]["sentiment"]), `"score"`) ||
			!strings.Contains(fmt.Sprint(flat[0]["sentences"]), `"begin_offset"`) {
			t.Errorf("ANALYZE_SENTIMENT flattened: %v", flat)
		}
	}

	// ANALYZE_SYNTAX runs SyntaxNet's Parsey McParseface locally, with or
	// without a local Gemma model: analyzing-syntax's sample text answers
	// the page's sample tokens.
	const sample = "Google, headquartered in Mountain View, unveiled the new Android phone at the Consumer Electronic Show.  " +
		"Sundar Pichai said in his keynote that users love their new Android phones."
	syn := understand("ANALYZE_SYNTAX", "(SELECT '"+sample+"' AS text_content)", ", 'UTF8' AS encoding_type")
	if len(syn) != 1 || syn[0]["ml_understand_text_status"] != "" {
		t.Fatalf("ANALYZE_SYNTAX: %v", syn)
	}
	var res struct {
		Language  string `json:"language"`
		Sentences []struct {
			Text struct {
				Content     string `json:"content"`
				BeginOffset int    `json:"begin_offset"`
			} `json:"text"`
		} `json:"sentences"`
		Tokens []struct {
			Text struct {
				Content     string `json:"content"`
				BeginOffset int    `json:"begin_offset"`
			} `json:"text"`
			PartOfSpeech   map[string]string `json:"part_of_speech"`
			DependencyEdge struct {
				HeadTokenIndex int    `json:"head_token_index"`
				Label          string `json:"label"`
			} `json:"dependency_edge"`
			Lemma string `json:"lemma"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(fmt.Sprint(syn[0]["result"])), &res); err != nil {
		t.Fatalf("ANALYZE_SYNTAX result %v: %v", syn[0]["result"], err)
	}
	if res.Language != "en" || len(res.Sentences) != 2 || res.Sentences[1].Text.BeginOffset != 105 || len(res.Tokens) != 32 {
		t.Fatalf("ANALYZE_SYNTAX: %s", syn[0]["result"])
	}
	g, dot := res.Tokens[0], res.Tokens[31]
	if g.Text.Content != "Google" || g.PartOfSpeech["tag"] != "NOUN" || g.PartOfSpeech["number"] != "SINGULAR" || g.PartOfSpeech["proper"] != "PROPER" ||
		g.DependencyEdge.HeadTokenIndex != 7 || g.DependencyEdge.Label != "NSUBJ" || g.Lemma != "Google" {
		t.Errorf("ANALYZE_SYNTAX token 0: %+v", g)
	}
	if dot.Text.Content != "." || dot.Text.BeginOffset != 179 || dot.PartOfSpeech["tag"] != "PUNCT" || dot.DependencyEdge.HeadTokenIndex != 20 ||
		dot.DependencyEdge.Label != "P" || dot.Lemma != "." {
		t.Errorf("ANALYZE_SYNTAX last token: %+v", dot)
	}
	if v := res.Tokens[7]; v.Text.Content != "unveiled" || v.DependencyEdge.Label != "ROOT" || v.DependencyEdge.HeadTokenIndex != 7 ||
		v.PartOfSpeech["tag"] != "VERB" || v.PartOfSpeech["tense"] != "PAST" || v.Lemma != "unveil" {
		t.Errorf("ANALYZE_SYNTAX token 7: %+v", v)
	}
	flatSyn := mlQuery(t, h, c, fmt.Sprintf("SELECT language, ARRAY_LENGTH(JSON_QUERY_ARRAY(tokens)) AS n, ml_understand_text_status AS status "+
		"FROM ML.UNDERSTAND_TEXT(MODEL `%[1]s.nl`, (SELECT comment AS text_content FROM `%[1]s.comments`), "+
		"STRUCT('analyze_syntax' AS nlu_option, TRUE AS flatten_json_output))", ds))
	if len(flatSyn) != 1 || flatSyn[0]["language"] != "en" || fmt.Sprint(flatSyn[0]["n"]) != "17" || flatSyn[0]["status"] != "" {
		t.Errorf("ANALYZE_SYNTAX flattened: %v", flatSyn)
	}
	for name, sql := range map[string]string{
		"no option":       "TABLE `%[1]s.reviews`, STRUCT(TRUE AS flatten_json_output)",
		"moderate text":   "TABLE `%[1]s.reviews`, STRUCT('MODERATE_TEXT' AS nlu_option)",
		"classify utf8":   "TABLE `%[1]s.reviews`, STRUCT('CLASSIFY_TEXT' AS nlu_option, 'UTF8' AS encoding_type)",
		"bad encoding":    "TABLE `%[1]s.reviews`, STRUCT('ANALYZE_SENTIMENT' AS nlu_option, 'UTF7' AS encoding_type)",
		"unknown option":  "TABLE `%[1]s.reviews`, STRUCT('ANALYZE_SENTIMENT' AS nlu_option, 1 AS model)",
		"no text_content": "TABLE `%[1]s.comments`, STRUCT('ANALYZE_SENTIMENT' AS nlu_option)",
	} {
		err := run(fmt.Sprintf("SELECT * FROM ML.UNDERSTAND_TEXT(MODEL `%[1]s.nl`, "+sql+")", ds))
		if err == nil || !strings.Contains(err.Error(), "400") && !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := run(fmt.Sprintf("SELECT * FROM ML.TRANSLATE(MODEL `%s.nl`, TABLE `%s.reviews`, STRUCT('DETECT_LANGUAGE' AS translate_mode))", ds, ds)); err == nil ||
		!strings.Contains(err.Error(), "ML.UNDERSTAND_TEXT") {
		t.Errorf("ML.TRANSLATE of the Natural Language model: %v", err)
	}
}

// stereoCall is a stereo WAV at 16 kHz: JFK's sample on the left channel,
// internal/speech's adaptation sample on the right, the shorter padded
// with silence (#1799, per-channel recognition).
func stereoCall(t *testing.T) []byte {
	t.Helper()
	read := func(name string) []float32 {
		b, err := os.ReadFile("../../internal/speech/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		s, err := embedding.DecodeWAVSpeech(b)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	left, right := read("jfk.wav"), read("adaptation.wav")
	n := max(len(left), len(right))
	b := make([]byte, 44+4*n)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+4*n))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 2)
	binary.LittleEndian.PutUint32(b[24:], 16000)
	binary.LittleEndian.PutUint32(b[28:], 4*16000)
	binary.LittleEndian.PutUint16(b[32:], 4)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(4*n))
	at := func(s []float32, i int) uint16 {
		if i >= len(s) {
			return 0
		}
		return uint16(int16(max(-32768, min(32767, math.Round(float64(s[i])*32767)))))
	}
	for i := range n {
		binary.LittleEndian.PutUint16(b[44+4*i:], at(left, i))
		binary.LittleEndian.PutUint16(b[46+4*i:], at(right, i))
	}
	return b
}
