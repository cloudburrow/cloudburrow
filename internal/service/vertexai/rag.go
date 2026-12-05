package vertexai

// Agent Platform's RAG Engine (#2402): VertexRagDataService (corpora, their
// files imported from Cloud Storage or uploaded, and the location's RAG
// Engine config) and VertexRagService's RetrieveContexts and AugmentPrompt,
// over gRPC and REST. A file is chunked and each chunk embedded with the
// corpus's embedding model, which must be one of the instance's local
// embedding models; the chunks' vectors live in the corpus's RagManagedDb
// (searched exactly here) or, with vector_db_config.vertex_vector_search,
// in the instance's served Vector Search index (vectorsearch.go), upserted
// and queried through its deployed index.
//
// Documented behaviour (the VertexRagDataService, VertexRagService and
// vertex_rag_data protos, cloud.google.com/go/aiplatform v1.127.0; the REST
// reference of projects.locations.ragCorpora, .ragFiles and
// ragEngineConfig; https://cloud.google.com/vertex-ai/generative-ai/docs/rag-engine/rag-overview,
// .../rag-quickstart, .../use-vertexai-vector-search, .../rag-engine-billing
// (the config's tiers), .../fine-tune-rag-parameters; read 2026-12-02):
//   - a corpus's display_name is required; create, update, delete and
//     imports are long-running; deleting a corpus with files needs force;
//   - the embedding model defaults to text-embedding-005 (not served here:
//     no substitution is made, so its imports fail naming the local
//     models); a model is named by
//     vertex_prediction_endpoint.endpoint, projects/{p}/locations/{l}/publishers/google/models/{model};
//   - ImportRagFiles reads gcs_source.uris, each an object, a folder or a
//     wildcard; a file already imported unchanged is skipped; its response
//     counts the imported, failed and skipped files;
//   - RetrieveContexts takes one corpus (or files of one corpus), top_k and
//     a vector distance or similarity threshold; a context's score is "the
//     distance or the similarity between the query and the context", for
//     COSINE_DISTANCE in [0, 2] with 0 the most relevant;
//   - the RAG Engine config's tier is Scaled, Basic or Unprovisioned, which
//     "Disables the RAG Engine service and deletes all your data held
//     within this service"; a corpus cannot be made while unprovisioned.
//
// Local: chunk sizes count whitespace-separated words, not the embedding
// model's tokens; a file is read as UTF-8 text (HTML with its tags
// removed), so PDF, DOCX and PPTX files fail their import; the
// RagManagedDb is searched exactly. UNVERIFIED (re-read 2026-12-02): the
// default chunk size and overlap (1024 and 200 here) and the default
// top_k (10 here) are not stated on the pages above, and nor is the
// default tier of a location never configured (Basic here).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/embedding"
)

const (
	ragDefaultModel   = "text-embedding-005"
	ragChunkSize      = 1024 // UNVERIFIED (re-read 2026-12-02), see above
	ragChunkOverlap   = 200  // UNVERIFIED (re-read 2026-12-02), see above
	ragDefaultTopK    = 10   // UNVERIFIED (re-read 2026-12-02), see above
	ragMaxFileBytes   = 10 << 20
	ragEmbedBatch     = 16
	ragUploadMaxBytes = 25 << 20
)

var (
	ragCorpusKind = &apKind{title: "RagCorpus", coll: "ragCorpora", field: "rag_corpus", id: regexp.MustCompile(`^[0-9]+$`),
		idRule: "it is generated", genID: true, mutable: []string{"display_name", "description", "vector_db_config"}}
	ragFileKind = &apKind{title: "RagFile", coll: "ragFiles", field: "rag_file", parent: ragCorpusKind, id: regexp.MustCompile(`^[0-9]+$`),
		idRule: "it is generated", genID: true}
	ragModelRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/publishers/google/models/([^/]+)$`)
	htmlTagRE  = regexp.MustCompile(`(?s)<script.*?</script>|<style.*?</style>|<[^>]*>`)
)

// ragChunk is one chunk of a RAG file and its embedding.
type ragChunk struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	Vec  []float32 `json:"vec,omitempty"`
}

type ragDataService struct {
	aiplatformpb.UnimplementedVertexRagDataServiceServer
	s *Server
}

type ragService struct {
	aiplatformpb.UnimplementedVertexRagServiceServer
	s *Server
}

// ragConfigName is the location's RAG Engine config.
func ragConfigName(parent string) string { return parent + "/ragEngineConfig" }

// ragUnprovisioned reports whether parent's RAG Engine is off; the caller
// holds st.mu.
func (st *apStore) ragUnprovisioned(parent string) bool {
	c, ok := st.res[ragConfigName(parent)].(*aiplatformpb.RagEngineConfig)
	return ok && c.GetRagManagedDbConfig().GetUnprovisioned() != nil
}

// ragModel is the corpus's embedding model ID, as the request named it.
func ragModel(c *aiplatformpb.RagCorpus) string {
	ep := c.GetVectorDbConfig().GetRagEmbeddingModelConfig().GetVertexPredictionEndpoint().GetEndpoint()
	if ep == "" {
		return ragDefaultModel
	}
	if m := ragModelRE.FindStringSubmatch(ep); m != nil {
		return m[1]
	}
	return ep
}

func checkRagCorpus(st *apStore, m proto.Message) error {
	c := m.(*aiplatformpb.RagCorpus)
	if err := checkDisplayName("rag_corpus.display_name", c.GetDisplayName()); err != nil {
		return err
	}
	if c.GetVertexAiSearchConfig() != nil {
		return apierror.Unimplemented("rag_corpus.vertex_ai_search_config: Vertex AI Search is not served on this instance")
	}
	if c.GetEncryptionSpec().GetKmsKeyName() != "" {
		return apierror.Unimplemented("rag_corpus.encryption_spec: customer-managed keys are not served for RAG Engine on this instance")
	}
	vdb := c.GetVectorDbConfig()
	if ep := vdb.GetRagEmbeddingModelConfig().GetVertexPredictionEndpoint().GetEndpoint(); ep != "" && !ragModelRE.MatchString(ep) {
		return apierror.Unimplemented("rag_corpus.vector_db_config.rag_embedding_model_config.vertex_prediction_endpoint.endpoint %q: only a publisher "+
			"model (projects/{project}/locations/{location}/publishers/google/models/{model}) is served as a RAG embedding model", ep)
	}
	switch db := vdb.GetVectorDb().(type) {
	case nil, *aiplatformpb.RagVectorDbConfig_RagManagedDb_:
	case *aiplatformpb.RagVectorDbConfig_VertexVectorSearch_:
		vs := db.VertexVectorSearch
		if vs.GetIndex() == "" || vs.GetIndexEndpoint() == "" {
			return apierror.InvalidArgument("rag_corpus.vector_db_config.vertex_vector_search needs index and index_endpoint")
		}
	case *aiplatformpb.RagVectorDbConfig_Pinecone_:
		return apierror.Unimplemented("rag_corpus.vector_db_config.pinecone: Pinecone is a hosted service no local instance reaches; " +
			"use rag_managed_db or vertex_vector_search")
	default:
		return apierror.Unimplemented("rag_corpus.vector_db_config: this vector database is not served")
	}
	if vdb.GetApiAuth() != nil {
		return apierror.Unimplemented("rag_corpus.vector_db_config.api_auth is used only by third-party vector databases, which are not served")
	}
	return nil
}

func ragCorpusView(c *aiplatformpb.RagCorpus) {
	c.CorpusStatus = &aiplatformpb.CorpusStatus{State: aiplatformpb.CorpusStatus_ACTIVE}
}

func (r *ragDataService) CreateRagCorpus(_ context.Context, req *aiplatformpb.CreateRagCorpusRequest) (*longrunningpb.Operation, error) {
	return r.s.apCreateOp(ragCorpusKind, req.GetParent(), "", req.GetRagCorpus(), func(st *apStore, m proto.Message) error {
		if st.ragUnprovisioned(req.GetParent()) {
			return apierror.FailedPrecondition("RAG Engine is Unprovisioned in %s: update its ragEngineConfig to the Basic or Scaled tier first", req.GetParent())
		}
		if err := checkRagCorpus(st, m); err != nil {
			return err
		}
		ragCorpusView(m.(*aiplatformpb.RagCorpus))
		return nil
	}, &aiplatformpb.CreateRagCorpusOperationMetadata{GenericMetadata: generic()})
}

func (r *ragDataService) UpdateRagCorpus(_ context.Context, req *aiplatformpb.UpdateRagCorpusRequest) (*longrunningpb.Operation, error) {
	in := req.GetRagCorpus()
	paths := []string{"display_name", "description"}
	if in.GetVectorDbConfig() != nil {
		paths = append(paths, "vector_db_config")
	}
	return r.s.apUpdateOp(ragCorpusKind, in, paths, false, func(st *apStore, m proto.Message) error {
		c := m.(*aiplatformpb.RagCorpus)
		prev := st.res[c.GetName()].(*aiplatformpb.RagCorpus)
		if in.GetVectorDbConfig() != nil && !proto.Equal(prev.GetVectorDbConfig(), c.GetVectorDbConfig()) {
			for _, n := range st.children(c.GetName()) {
				if ragFileKind.nameOK(n) {
					return apierror.FailedPrecondition("RagCorpus %s holds RagFiles: its vector_db_config cannot change", c.GetName())
				}
			}
		}
		return checkRagCorpus(st, c)
	}, &aiplatformpb.UpdateRagCorpusOperationMetadata{GenericMetadata: generic()})
}

func (r *ragDataService) GetRagCorpus(_ context.Context, req *aiplatformpb.GetRagCorpusRequest) (*aiplatformpb.RagCorpus, error) {
	return apGetAs[*aiplatformpb.RagCorpus](r.s, ragCorpusKind, req.GetName())
}

func (r *ragDataService) ListRagCorpora(_ context.Context, req *aiplatformpb.ListRagCorporaRequest) (*aiplatformpb.ListRagCorporaResponse, error) {
	items, next, err := apListAs[*aiplatformpb.RagCorpus](r.s, ragCorpusKind, req.GetParent(), "", "", req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListRagCorporaResponse{RagCorpora: items, NextPageToken: next}, nil
}

func (r *ragDataService) DeleteRagCorpus(ctx context.Context, req *aiplatformpb.DeleteRagCorpusRequest) (*longrunningpb.Operation, error) {
	st := r.s.agentPlatform()
	st.mu.Lock()
	m, err := st.lookup(ragCorpusKind, "name", req.GetName())
	var files []string
	if err == nil {
		for _, n := range st.children(req.GetName()) {
			if ragFileKind.nameOK(n) {
				files = append(files, n)
			}
		}
		if len(files) > 0 && !req.GetForce() {
			err = apierror.FailedPrecondition("RagCorpus %s holds %d RagFiles; delete them first, or set force", req.GetName(), len(files))
		}
	}
	if err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	c := m.(*aiplatformpb.RagCorpus)
	var ids []string
	for _, f := range files {
		ids = append(ids, st.chunkIDs(f)...)
	}
	st.drop(req.GetName())
	st.save()
	st.mu.Unlock()
	r.s.ragRemoveVectors(ctx, c, ids)
	return r.s.finished(req.GetName(), &aiplatformpb.DeleteOperationMetadata{GenericMetadata: generic()}, &emptypb.Empty{}, nil)
}

func (st *apStore) chunkIDs(file string) []string {
	var out []string
	if d := st.data[file]; d != nil {
		for _, c := range d.Chunks {
			out = append(out, c.ID)
		}
	}
	return out
}

// ragRemoveVectors removes a Vector Search corpus's chunks from its index.
func (s *Server) ragRemoveVectors(ctx context.Context, c *aiplatformpb.RagCorpus, ids []string) {
	vs := c.GetVectorDbConfig().GetVertexVectorSearch()
	if vs == nil || len(ids) == 0 {
		return
	}
	for len(ids) > 0 {
		n := min(len(ids), vsMaxUpsert)
		_, _ = (&indexService{s: s}).RemoveDatapoints(ctx, &aiplatformpb.RemoveDatapointsRequest{Index: vs.GetIndex(), DatapointIds: ids[:n]})
		ids = ids[n:]
	}
}

// ---- files

func (r *ragDataService) GetRagFile(_ context.Context, req *aiplatformpb.GetRagFileRequest) (*aiplatformpb.RagFile, error) {
	return apGetAs[*aiplatformpb.RagFile](r.s, ragFileKind, req.GetName())
}

func (r *ragDataService) ListRagFiles(_ context.Context, req *aiplatformpb.ListRagFilesRequest) (*aiplatformpb.ListRagFilesResponse, error) {
	items, next, err := apListAs[*aiplatformpb.RagFile](r.s, ragFileKind, req.GetParent(), "", "", req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.ListRagFilesResponse{RagFiles: items, NextPageToken: next}, nil
}

func (r *ragDataService) DeleteRagFile(ctx context.Context, req *aiplatformpb.DeleteRagFileRequest) (*longrunningpb.Operation, error) {
	st := r.s.agentPlatform()
	st.mu.Lock()
	if _, err := st.lookup(ragFileKind, "name", req.GetName()); err != nil {
		st.mu.Unlock()
		return nil, grpcError(err)
	}
	c, _ := st.res[apParent(req.GetName())].(*aiplatformpb.RagCorpus)
	ids := st.chunkIDs(req.GetName())
	st.drop(req.GetName())
	st.save()
	st.mu.Unlock()
	r.s.ragRemoveVectors(ctx, c, ids)
	return r.s.finished(req.GetName(), &aiplatformpb.DeleteOperationMetadata{GenericMetadata: generic()}, &emptypb.Empty{}, nil)
}

// chunkWords splits text into chunks of size words overlapping by overlap.
func chunkWords(text string, size, overlap int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	if size <= 0 {
		size = ragChunkSize
	}
	if overlap < 0 || overlap >= size {
		overlap = 0
	}
	var out []string
	for i := 0; i < len(words); i += size - overlap {
		end := min(i+size, len(words))
		out = append(out, strings.Join(words[i:end], " "))
		if end == len(words) {
			break
		}
	}
	return out
}

// chunking reads a transformation config's chunk size and overlap.
func chunking(tc *aiplatformpb.RagFileTransformationConfig) (int, int, error) {
	fl := tc.GetRagFileChunkingConfig().GetFixedLengthChunking()
	size, overlap := int(fl.GetChunkSize()), int(fl.GetChunkOverlap())
	if fl == nil {
		return ragChunkSize, ragChunkOverlap, nil
	}
	if size < 0 || overlap < 0 {
		return 0, 0, apierror.InvalidArgument("rag_file_chunking_config.fixed_length_chunking: chunk_size and chunk_overlap must not be negative")
	}
	if size == 0 {
		size = ragChunkSize
	}
	if overlap >= size {
		return 0, 0, apierror.InvalidArgument("rag_file_chunking_config.fixed_length_chunking.chunk_overlap %d must be less than chunk_size %d", overlap, size)
	}
	return size, overlap, nil
}

// fileText reads a file's text by its name's type.
func fileText(name string, b []byte) (string, error) {
	switch strings.ToLower(path.Ext(name)) {
	case ".pdf", ".docx", ".pptx", ".doc", ".ppt":
		return "", fmt.Errorf("%s: PDF, DOCX and PPTX files are not parsed on this instance; import their text as .txt, .md or .html", name)
	case ".html", ".htm":
		return strings.Join(strings.Fields(htmlTagRE.ReplaceAllString(string(b), " ")), " "), nil
	}
	if !isUTF8Text(b) {
		return "", fmt.Errorf("%s is not UTF-8 text", name)
	}
	return string(b), nil
}

func isUTF8Text(b []byte) bool {
	s := string(b)
	return strings.ToValidUTF8(s, "�") == s && !strings.ContainsRune(s, 0)
}

// ragEmbed embeds texts with the corpus's model.
func (s *Server) ragEmbed(ctx context.Context, c *aiplatformpb.RagCorpus, texts []string, task string) ([][]float32, error) {
	model := ragModel(c)
	if _, err := embeddingModelID(model, "RAG Engine"); err != nil {
		return nil, err
	}
	e, err := s.embedderFor(model, "RAG Engine")
	if err != nil {
		return nil, err
	}
	var out [][]float32
	for i := 0; i < len(texts); i += ragEmbedBatch {
		var in []embedding.Input
		for _, t := range texts[i:min(i+ragEmbedBatch, len(texts))] {
			in = append(in, embedding.Input{Content: t, TaskType: task})
		}
		res, err := e.Embed(ctx, in, 0, true)
		if err != nil {
			return nil, err
		}
		for _, r := range res {
			out = append(out, r.Values)
		}
	}
	return out, nil
}

// ragSource is one file to import: its URI, display name and bytes.
type ragSource struct {
	uri, display string
	data         []byte
	err          error
}

// importFile chunks, embeds and stores one file, answering its RagFile;
// skipped reports an unchanged file.
func (s *Server) importFile(ctx context.Context, corpus *aiplatformpb.RagCorpus, src ragSource, size, overlap int, file *aiplatformpb.RagFile) (*aiplatformpb.RagFile, bool, error) {
	sum := sha256.Sum256(src.data)
	hash := hex.EncodeToString(sum[:])
	st := s.agentPlatform()
	st.mu.Lock()
	var prev *aiplatformpb.RagFile
	for _, n := range st.children(corpus.GetName()) {
		if f, ok := st.res[n].(*aiplatformpb.RagFile); ok && src.uri != "" && f.GetGcsSource() != nil && len(f.GetGcsSource().GetUris()) == 1 &&
			f.GetGcsSource().GetUris()[0] == src.uri {
			prev = f
		}
	}
	prevHash := ""
	if prev != nil {
		prevHash = st.dataOf(prev.GetName()).hash()
	}
	st.mu.Unlock()
	if prev != nil && prevHash == hash && prev.GetFileStatus().GetState() == aiplatformpb.FileStatus_ACTIVE {
		return prev, true, nil
	}
	text, err := fileText(src.display, src.data)
	if err != nil {
		return nil, false, apierror.InvalidArgument("%v", err)
	}
	pieces := chunkWords(text, size, overlap)
	vecs, err := s.ragEmbed(ctx, corpus, pieces, "RETRIEVAL_DOCUMENT")
	if err != nil {
		return nil, false, err
	}
	if prev != nil {
		file = prev
	}
	st.mu.Lock()
	if _, ok := st.res[corpus.GetName()]; !ok {
		st.mu.Unlock()
		return nil, false, apierror.NotFound("RagCorpus %s was deleted during the import", corpus.GetName())
	}
	var out *aiplatformpb.RagFile
	if prev == nil {
		m, err := st.create(ragFileKind, corpus.GetName(), "", file)
		if err != nil {
			st.mu.Unlock()
			return nil, false, err
		}
		out = m.(*aiplatformpb.RagFile)
	} else {
		out = proto.Clone(prev).(*aiplatformpb.RagFile)
		apSetTime(out, "update_time", time.Now())
	}
	out.FileStatus = &aiplatformpb.FileStatus{State: aiplatformpb.FileStatus_ACTIVE}
	oldIDs := st.chunkIDs(out.GetName())
	var chunks []ragChunk
	for i, p := range pieces {
		chunks = append(chunks, ragChunk{ID: apID(out.GetName()) + "-" + fmt.Sprint(i), Text: p, Vec: vecs[i]})
	}
	st.res[out.GetName()] = out
	d := st.dataOf(out.GetName())
	d.Chunks = chunks
	d.Blobs = map[string][]byte{"sha256": []byte(hash)}
	st.mu.Unlock()
	if vs := corpus.GetVectorDbConfig().GetVertexVectorSearch(); vs != nil {
		var drop []string
		for _, id := range oldIDs {
			if !strings.HasPrefix(id, apID(out.GetName())+"-") || len(chunks) == 0 {
				drop = append(drop, id)
			}
		}
		s.ragRemoveVectors(ctx, corpus, drop)
		if err := s.ragUpsert(ctx, vs.GetIndex(), chunks); err != nil {
			st.mu.Lock()
			out = proto.Clone(out).(*aiplatformpb.RagFile)
			out.FileStatus = &aiplatformpb.FileStatus{State: aiplatformpb.FileStatus_ERROR, ErrorStatus: apierror.From(err).Message}
			st.res[out.GetName()] = out
			st.mu.Unlock()
			return out, false, err
		}
		// The vectors live in the index; the chunks keep their text.
		st.mu.Lock()
		for i := range d.Chunks {
			d.Chunks[i].Vec = nil
		}
		st.mu.Unlock()
	}
	return proto.Clone(out).(*aiplatformpb.RagFile), false, nil
}

func (d *apData) hash() string {
	if d == nil {
		return ""
	}
	return string(d.Blobs["sha256"])
}

// ragUpsert writes chunks to a STREAM_UPDATE Vector Search index.
func (s *Server) ragUpsert(ctx context.Context, index string, chunks []ragChunk) error {
	for len(chunks) > 0 {
		n := min(len(chunks), vsMaxUpsert)
		var dps []*aiplatformpb.IndexDatapoint
		for _, c := range chunks[:n] {
			dps = append(dps, &aiplatformpb.IndexDatapoint{DatapointId: c.ID, FeatureVector: c.Vec})
		}
		if _, err := (&indexService{s: s}).UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: index, Datapoints: dps}); err != nil {
			return apierror.FailedPrecondition("upserting the chunks into Vector Search index %s: %v", index, apierror.From(err).Message)
		}
		chunks = chunks[n:]
	}
	return nil
}

// ragObjects is the instance's Cloud Storage, as the pipeline runner reads it.
func (s *Server) ragObjects() (objectStore, error) {
	nb := s.notebooks()
	nb.mu.Lock()
	runner := nb.pipelineRunner
	nb.mu.Unlock()
	o, ok := runner.(objectStore)
	if !ok || runner == nil {
		return nil, apierror.FailedPrecondition("ImportRagFiles reads Cloud Storage, which this instance does not serve (start with --services including storage)")
	}
	return o, nil
}

// ragGCSSources lists the objects uris name: each an object, a folder or a
// pattern with wildcards.
func ragGCSSources(ctx context.Context, store objectStore, uris []string) ([]ragSource, error) {
	var out []ragSource
	for _, u := range uris {
		b, o, err := monGCS("import_rag_files_config.gcs_source.uris", u)
		if err != nil {
			return nil, err
		}
		var names []string
		switch {
		case strings.ContainsAny(o, "*?["):
			prefix := o[:strings.IndexAny(o, "*?[")]
			all, err := store.ListObjects(ctx, b, prefix)
			if err != nil {
				return nil, err
			}
			for _, n := range all {
				if ok, _ := path.Match(o, n); ok || (strings.Contains(o, "**") && strings.HasPrefix(n, prefix)) {
					names = append(names, n)
				}
			}
		default:
			if data, err := store.ReadObject(ctx, b, o, 0); err == nil && o != "" && !strings.HasSuffix(o, "/") {
				out = append(out, ragSource{uri: u, display: path.Base(o), data: data})
				continue
			}
			prefix := o
			if prefix != "" && !strings.HasSuffix(prefix, "/") {
				prefix += "/"
			}
			all, err := store.ListObjects(ctx, b, prefix)
			if err != nil {
				return nil, err
			}
			for _, n := range all {
				if !strings.HasSuffix(n, "/") {
					names = append(names, n)
				}
			}
			if len(names) == 0 {
				return nil, apierror.NotFound("%s names no object", u)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			data, err := store.ReadObject(ctx, b, n, 0)
			src := ragSource{uri: "gs://" + b + "/" + n, display: path.Base(n), data: data, err: err}
			if err == nil && len(data) > ragMaxFileBytes {
				src.err = fmt.Errorf("%s is larger than %d bytes", src.uri, ragMaxFileBytes)
			}
			out = append(out, src)
		}
	}
	return out, nil
}

func (r *ragDataService) ImportRagFiles(_ context.Context, req *aiplatformpb.ImportRagFilesRequest) (*longrunningpb.Operation, error) {
	cfg := req.GetImportRagFilesConfig()
	if cfg == nil {
		return nil, grpcError(apierror.InvalidArgument("import_rag_files_config is required"))
	}
	if cfg.GetGcsSource() == nil {
		return nil, grpcError(apierror.Unimplemented("import_rag_files_config: only gcs_source is served; Google Drive, Slack, Jira and SharePoint " +
			"are hosted services no local instance reaches"))
	}
	if len(cfg.GetGcsSource().GetUris()) == 0 {
		return nil, grpcError(apierror.InvalidArgument("import_rag_files_config.gcs_source.uris is required"))
	}
	if cfg.GetPartialFailureSink() != nil || cfg.GetImportResultSink() != nil {
		return nil, grpcError(apierror.Unimplemented("import_rag_files_config: partial failure and import result sinks are not served"))
	}
	// An empty parsing config is the default parser, which the Python SDK
	// sends with every import; only the layout and LLM parsers are refused.
	if pc := cfg.GetRagFileParsingConfig(); pc.GetLayoutParser() != nil || pc.GetLlmParser() != nil {
		return nil, grpcError(apierror.Unimplemented("import_rag_files_config.rag_file_parsing_config: layout and LLM parsers are not served"))
	}
	size, overlap, err := chunking(cfg.GetRagFileTransformationConfig())
	if err != nil {
		return nil, grpcError(err)
	}
	store, err := r.s.ragObjects()
	if err != nil {
		return nil, grpcError(err)
	}
	st := r.s.agentPlatform()
	st.mu.Lock()
	m, err := st.lookup(ragCorpusKind, "parent", req.GetParent())
	st.mu.Unlock()
	if err != nil {
		return nil, grpcError(err)
	}
	corpus := proto.Clone(m).(*aiplatformpb.RagCorpus)
	var cid int64
	_, _ = fmt.Sscan(apID(corpus.GetName()), &cid)
	op := r.s.newOp(req.GetParent())
	now := time.Now()
	meta := &aiplatformpb.ImportRagFilesOperationMetadata{GenericMetadata: genericMeta(now, now), RagCorpusId: cid, ImportRagFilesConfig: cfg}
	_ = r.s.ops.SetMetadata(op, meta)
	st.bg.Add(1)
	go func() {
		defer st.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		srcs, err := ragGCSSources(ctx, store, cfg.GetGcsSource().GetUris())
		if err != nil {
			_ = r.s.ops.Fail(op, err)
			return
		}
		resp := &aiplatformpb.ImportRagFilesResponse{}
		var firstErr error
		for i, src := range srcs {
			if src.err == nil {
				_, skipped, err := r.s.importFile(ctx, corpus, src, size, overlap, &aiplatformpb.RagFile{DisplayName: src.display,
					RagFileSource: &aiplatformpb.RagFile_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{src.uri}}}})
				switch {
				case err != nil:
					src.err = err
				case skipped:
					resp.SkippedRagFilesCount++
				default:
					resp.ImportedRagFilesCount++
				}
			}
			if src.err != nil {
				resp.FailedRagFilesCount++
				if firstErr == nil {
					firstErr = src.err
				}
			}
			m := proto.Clone(meta).(*aiplatformpb.ImportRagFilesOperationMetadata)
			m.ProgressPercentage = int32((i + 1) * 100 / len(srcs))
			m.GenericMetadata = genericMeta(now, time.Now())
			_ = r.s.ops.SetMetadata(op, m)
		}
		st.mu.Lock()
		st.save()
		st.mu.Unlock()
		if resp.ImportedRagFilesCount == 0 && resp.SkippedRagFilesCount == 0 && firstErr != nil {
			_ = r.s.ops.Fail(op, firstErr)
			return
		}
		_ = r.s.ops.Succeed(op, resp)
	}()
	return r.s.opView(op)
}

func (r *ragDataService) UploadRagFile(_ context.Context, req *aiplatformpb.UploadRagFileRequest) (*aiplatformpb.UploadRagFileResponse, error) {
	return nil, grpcError(apierror.InvalidArgument("UploadRagFile carries the file's bytes: send it as a multipart upload to " +
		"POST /upload/v1/{parent}/ragFiles:upload, as the client libraries do"))
}

// serveRagUpload serves POST /upload/{v}/{parent}/ragFiles:upload: a
// multipart body of the UploadRagFileRequest's JSON ("metadata") and the
// file ("file").
func (s *Server) serveRagUpload(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/upload/")
	v, rest, _ := strings.Cut(p, "/")
	parent, ok := strings.CutSuffix(rest, "/ragFiles:upload")
	if r.Method != http.MethodPost || (v != "v1" && v != "v1beta1") || !ok {
		s.notFound(w, r)
		return
	}
	resp, err := s.ragUpload(r, parent)
	if err != nil {
		apierror.WriteJSON(w, err)
		return
	}
	b, _ := protojson.Marshal(resp)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(b)
}

func (s *Server) ragUpload(r *http.Request, parent string) (*aiplatformpb.UploadRagFileResponse, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		return nil, apierror.InvalidArgument("the upload must be multipart: the request's JSON as \"metadata\" and the file as \"file\"")
	}
	mr := multipart.NewReader(io.LimitReader(r.Body, ragUploadMaxBytes+1<<20), params["boundary"])
	req := &aiplatformpb.UploadRagFileRequest{}
	var data []byte
	display := ""
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, apierror.InvalidArgument("reading the multipart body: %v", err)
		}
		b, err := io.ReadAll(io.LimitReader(part, ragUploadMaxBytes+1))
		if err != nil {
			return nil, apierror.InvalidArgument("reading the multipart body: %v", err)
		}
		switch part.FormName() {
		case "metadata":
			if err := lenient.Unmarshal(b, req); err != nil {
				// The Python SDK's upload_file sends str() of a dict, a
				// Python literal, which Google's upload accepts too.
				j, ok := pythonLiteralJSON(b)
				if !ok || lenient.Unmarshal(j, req) != nil {
					return nil, apierror.InvalidArgument("metadata: %v", err)
				}
			}
		case "file":
			if len(b) > ragUploadMaxBytes {
				return nil, apierror.InvalidArgument("the file is larger than %d bytes", ragUploadMaxBytes)
			}
			data, display = b, part.FileName()
		}
	}
	if data == nil {
		return nil, apierror.InvalidArgument("the upload has no \"file\" part")
	}
	f := req.GetRagFile()
	if f == nil {
		f = &aiplatformpb.RagFile{}
	}
	if err := checkDisplayName("rag_file.display_name", f.GetDisplayName()); err != nil {
		return nil, err
	}
	if display == "" {
		display = f.GetDisplayName()
	}
	size, overlap, err := chunking(req.GetUploadRagFileConfig().GetRagFileTransformationConfig())
	if err != nil {
		return nil, err
	}
	st := s.agentPlatform()
	st.mu.Lock()
	m, err := st.lookup(ragCorpusKind, "parent", parent)
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f = proto.Clone(f).(*aiplatformpb.RagFile)
	f.RagFileSource = &aiplatformpb.RagFile_DirectUploadSource{DirectUploadSource: &aiplatformpb.DirectUploadSource{}}
	if path.Ext(display) == "" {
		display += ".txt"
	}
	out, _, err := s.importFile(r.Context(), m.(*aiplatformpb.RagCorpus), ragSource{display: display, data: data}, size, overlap, f)
	st.mu.Lock()
	st.save()
	st.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &aiplatformpb.UploadRagFileResponse{Result: &aiplatformpb.UploadRagFileResponse_RagFile{RagFile: out}}, nil
}

// pythonLiteralJSON converts a Python literal of dicts, lists, strings,
// numbers, True, False and None (repr's form) to JSON.
func pythonLiteralJSON(b []byte) ([]byte, bool) {
	var out bytes.Buffer
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '\'' || c == '"':
			var sb strings.Builder
			j := i + 1
			for ; j < len(b) && b[j] != c; j++ {
				if b[j] == '\\' && j+1 < len(b) {
					j++
					switch b[j] {
					case 'n':
						sb.WriteByte('\n')
					case 't':
						sb.WriteByte('\t')
					case 'r':
						sb.WriteByte('\r')
					default:
						sb.WriteByte(b[j])
					}
					continue
				}
				sb.WriteByte(b[j])
			}
			if j >= len(b) {
				return nil, false
			}
			q, _ := json.Marshal(sb.String())
			out.Write(q)
			i = j
		case bytes.HasPrefix(b[i:], []byte("True")):
			out.WriteString("true")
			i += 3
		case bytes.HasPrefix(b[i:], []byte("False")):
			out.WriteString("false")
			i += 4
		case bytes.HasPrefix(b[i:], []byte("None")):
			out.WriteString("null")
			i += 3
		default:
			out.WriteByte(c)
		}
	}
	return out.Bytes(), json.Valid(out.Bytes())
}

// ---- RAG Engine config

func (r *ragDataService) GetRagEngineConfig(_ context.Context, req *aiplatformpb.GetRagEngineConfigRequest) (*aiplatformpb.RagEngineConfig, error) {
	parent, ok := strings.CutSuffix(req.GetName(), "/ragEngineConfig")
	if _, _, err := parseParent("name", parent); err != nil || !ok {
		return nil, grpcError(apierror.InvalidArgument("name %q is not projects/{project}/locations/{location}/ragEngineConfig", req.GetName()))
	}
	st := r.s.agentPlatform()
	st.mu.Lock()
	defer st.mu.Unlock()
	if c, ok := st.res[req.GetName()]; ok {
		return proto.Clone(c).(*aiplatformpb.RagEngineConfig), nil
	}
	return &aiplatformpb.RagEngineConfig{Name: req.GetName(), RagManagedDbConfig: &aiplatformpb.RagManagedDbConfig{
		Tier: &aiplatformpb.RagManagedDbConfig_Basic_{Basic: &aiplatformpb.RagManagedDbConfig_Basic{}}}}, nil
}

func (r *ragDataService) UpdateRagEngineConfig(ctx context.Context, req *aiplatformpb.UpdateRagEngineConfigRequest) (*longrunningpb.Operation, error) {
	c := req.GetRagEngineConfig()
	parent, ok := strings.CutSuffix(c.GetName(), "/ragEngineConfig")
	if _, _, err := parseParent("rag_engine_config.name", parent); err != nil || !ok {
		return nil, grpcError(apierror.InvalidArgument("rag_engine_config.name %q is not projects/{project}/locations/{location}/ragEngineConfig", c.GetName()))
	}
	if c.GetRagManagedDbConfig().GetTier() == nil {
		return nil, grpcError(apierror.InvalidArgument("rag_engine_config.rag_managed_db_config's tier is required: scaled, basic or unprovisioned"))
	}
	st := r.s.agentPlatform()
	st.mu.Lock()
	type gone struct {
		c   *aiplatformpb.RagCorpus
		ids []string
	}
	var dropped []gone
	if c.GetRagManagedDbConfig().GetUnprovisioned() != nil {
		// "Disables the RAG Engine service and deletes all your data held
		// within this service."
		for _, n := range sortedNames(st.res) {
			if corpus, ok := st.res[n].(*aiplatformpb.RagCorpus); ok && apParent(n) == parent {
				g := gone{c: corpus}
				for _, f := range st.children(n) {
					g.ids = append(g.ids, st.chunkIDs(f)...)
				}
				dropped = append(dropped, g)
				st.drop(n)
			}
		}
	}
	out := &aiplatformpb.RagEngineConfig{Name: c.GetName(), RagManagedDbConfig: proto.Clone(c.GetRagManagedDbConfig()).(*aiplatformpb.RagManagedDbConfig)}
	st.res[c.GetName()] = out
	st.save()
	st.mu.Unlock()
	for _, g := range dropped {
		r.s.ragRemoveVectors(ctx, g.c, g.ids)
	}
	return r.s.finished(c.GetName(), &aiplatformpb.UpdateRagEngineConfigOperationMetadata{GenericMetadata: generic()}, out, nil)
}

// ---- retrieval

// ragHit is one retrieved chunk.
type ragHit struct {
	file  *aiplatformpb.RagFile
	chunk ragChunk
	score float64
}

// retrieve answers the chunks of one corpus (or some of its files)
// nearest to query, at most topK, within the threshold.
func (s *Server) retrieve(ctx context.Context, parent string, resources []*aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource,
	query string, topK int, maxDistance, minSimilarity *float64) ([]ragHit, error) {
	if _, _, err := parseParent("parent", parent); err != nil {
		return nil, err
	}
	if len(resources) != 1 {
		return nil, apierror.InvalidArgument("vertex_rag_store.rag_resources: exactly one corpus (or files of one corpus) is supported, got %d", len(resources))
	}
	if strings.TrimSpace(query) == "" {
		return nil, apierror.InvalidArgument("query.text is required")
	}
	res := resources[0]
	if topK <= 0 {
		topK = ragDefaultTopK
	}
	st := s.agentPlatform()
	st.mu.Lock()
	m, err := st.lookup(ragCorpusKind, "rag_resources[0].rag_corpus", res.GetRagCorpus())
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	if apParent(res.GetRagCorpus()) != parent {
		st.mu.Unlock()
		return nil, apierror.InvalidArgument("rag_resources[0].rag_corpus %s is not in %s", res.GetRagCorpus(), parent)
	}
	corpus := proto.Clone(m).(*aiplatformpb.RagCorpus)
	want := map[string]bool{}
	for _, id := range res.GetRagFileIds() {
		n := corpus.GetName() + "/ragFiles/" + id
		if _, ok := st.res[n]; !ok {
			st.mu.Unlock()
			return nil, apierror.NotFound("RagFile %s not found", n)
		}
		want[n] = true
	}
	files := map[string]*aiplatformpb.RagFile{}
	chunks := map[string]ragChunk{}
	chunkFile := map[string]string{}
	for _, n := range st.children(corpus.GetName()) {
		f, ok := st.res[n].(*aiplatformpb.RagFile)
		if !ok || (len(want) > 0 && !want[n]) {
			continue
		}
		files[n] = proto.Clone(f).(*aiplatformpb.RagFile)
		for _, c := range st.chunkList(n) {
			chunks[c.ID] = c
			chunkFile[c.ID] = n
		}
	}
	st.mu.Unlock()
	qv, err := s.ragEmbed(ctx, corpus, []string{query}, "RETRIEVAL_QUERY")
	if err != nil {
		return nil, err
	}
	var hits []ragHit
	if vs := corpus.GetVectorDbConfig().GetVertexVectorSearch(); vs != nil {
		hits, err = s.ragSearchIndex(ctx, vs, qv[0], topK, chunks, chunkFile, files)
		if err != nil {
			return nil, err
		}
	} else {
		for id, c := range chunks {
			hits = append(hits, ragHit{file: files[chunkFile[id]], chunk: c, score: cosineDistance(qv[0], c.Vec)})
		}
		sort.Slice(hits, func(i, j int) bool {
			if hits[i].score != hits[j].score {
				return hits[i].score < hits[j].score
			}
			return hits[i].chunk.ID < hits[j].chunk.ID
		})
	}
	var out []ragHit
	for _, h := range hits {
		if maxDistance != nil && h.score > *maxDistance {
			continue
		}
		if minSimilarity != nil && 1-h.score < *minSimilarity {
			continue
		}
		out = append(out, h)
		if len(out) == topK {
			break
		}
	}
	return out, nil
}

// chunkList is a file's chunks; the caller holds st.mu.
func (st *apStore) chunkList(file string) []ragChunk {
	if d := st.data[file]; d != nil {
		return append([]ragChunk(nil), d.Chunks...)
	}
	return nil
}

func cosineDistance(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 2
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 1
	}
	return 1 - dot/math.Sqrt(na*nb)
}

// ragSearchIndex queries the deployed index of a Vector Search corpus.
func (s *Server) ragSearchIndex(ctx context.Context, vs *aiplatformpb.RagVectorDbConfig_VertexVectorSearch, q []float32, topK int,
	chunks map[string]ragChunk, chunkFile map[string]string, files map[string]*aiplatformpb.RagFile) ([]ragHit, error) {
	ep, err := (&indexEndpointService{s: s}).GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: vs.GetIndexEndpoint()})
	if err != nil {
		return nil, apierror.FailedPrecondition("the corpus's index endpoint %s: %v", vs.GetIndexEndpoint(), apierror.From(err).Message)
	}
	deployed := ""
	for _, d := range ep.GetDeployedIndexes() {
		if d.GetIndex() == vs.GetIndex() {
			deployed = d.GetId()
		}
	}
	if deployed == "" {
		return nil, apierror.FailedPrecondition("index %s is not deployed to index endpoint %s", vs.GetIndex(), vs.GetIndexEndpoint())
	}
	// Ask for more than topK: the index holds every corpus's chunks it was
	// given, and only this corpus's (and the asked files') count.
	resp, err := (&matchService{s: s}).FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: vs.GetIndexEndpoint(), DeployedIndexId: deployed,
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: q},
			NeighborCount: int32(min(vsMaxNeighbors, topK+len(chunks)))}}})
	if err != nil {
		return nil, apierror.FailedPrecondition("querying Vector Search index %s: %v", vs.GetIndex(), apierror.From(err).Message)
	}
	var out []ragHit
	for _, nn := range resp.GetNearestNeighbors() {
		for _, n := range nn.GetNeighbors() {
			id := n.GetDatapoint().GetDatapointId()
			if c, ok := chunks[id]; ok {
				out = append(out, ragHit{file: files[chunkFile[id]], chunk: c, score: n.GetDistance()})
			}
		}
	}
	return out, nil
}

func ragContexts(hits []ragHit) *aiplatformpb.RagContexts {
	out := &aiplatformpb.RagContexts{}
	for _, h := range hits {
		score := h.score
		uri := ""
		if g := h.file.GetGcsSource(); g != nil && len(g.GetUris()) > 0 {
			uri = g.GetUris()[0]
		}
		out.Contexts = append(out.Contexts, &aiplatformpb.RagContexts_Context{SourceUri: uri, SourceDisplayName: h.file.GetDisplayName(),
			Text: h.chunk.Text, Score: &score, Chunk: &aiplatformpb.RagChunk{Text: h.chunk.Text}})
	}
	return out
}

// retrievalConfig reads a query's top_k and thresholds, refusing what is
// not served.
func retrievalConfig(q *aiplatformpb.RagQuery) (int, *float64, *float64, error) {
	cfg := q.GetRagRetrievalConfig()
	if cfg.GetRanking() != nil {
		return 0, nil, nil, apierror.Unimplemented("rag_retrieval_config.ranking: the Vertex AI ranking API and LLM rerankers are not served on this instance")
	}
	if cfg.GetFilter().GetMetadataFilter() != "" {
		return 0, nil, nil, apierror.Unimplemented("rag_retrieval_config.filter.metadata_filter is not served: files imported here carry no metadata")
	}
	var maxD, minS *float64
	switch t := cfg.GetFilter().GetVectorDbThreshold().(type) {
	case *aiplatformpb.RagRetrievalConfig_Filter_VectorDistanceThreshold:
		maxD = &t.VectorDistanceThreshold
	case *aiplatformpb.RagRetrievalConfig_Filter_VectorSimilarityThreshold:
		minS = &t.VectorSimilarityThreshold
	}
	return int(cfg.GetTopK()), maxD, minS, nil
}

func (r *ragService) RetrieveContexts(ctx context.Context, req *aiplatformpb.RetrieveContextsRequest) (*aiplatformpb.RetrieveContextsResponse, error) {
	store := req.GetVertexRagStore()
	if store == nil {
		return nil, grpcError(apierror.InvalidArgument("vertex_rag_store is required"))
	}
	topK, maxD, minS, err := retrievalConfig(req.GetQuery())
	if err != nil {
		return nil, grpcError(err)
	}
	if maxD == nil {
		maxD = store.VectorDistanceThreshold
	}
	hits, err := r.s.retrieve(ctx, req.GetParent(), store.GetRagResources(), req.GetQuery().GetText(), topK, maxD, minS)
	if err != nil {
		return nil, grpcError(err)
	}
	return &aiplatformpb.RetrieveContextsResponse{Contexts: ragContexts(hits)}, nil
}

// AugmentPrompt retrieves contexts for the last content's text and answers
// them as facts, the prompt followed by them.
// UNVERIFIED (re-read 2026-12-02, the AugmentPromptRequest proto and the
// REST page): the augmented prompt's layout is not documented; here it
// is the contents with a user part listing the facts' texts appended.
func (r *ragService) AugmentPrompt(ctx context.Context, req *aiplatformpb.AugmentPromptRequest) (*aiplatformpb.AugmentPromptResponse, error) {
	store := req.GetVertexRagStore()
	if store == nil {
		return nil, grpcError(apierror.InvalidArgument("vertex_rag_store is required"))
	}
	contents := req.GetContents()
	if len(contents) == 0 {
		return nil, grpcError(apierror.InvalidArgument("contents is required"))
	}
	var query []string
	for _, p := range contents[len(contents)-1].GetParts() {
		if t := p.GetText(); t != "" {
			query = append(query, t)
		}
	}
	var res []*aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource
	for _, x := range store.GetRagResources() {
		res = append(res, &aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource{RagCorpus: x.GetRagCorpus(), RagFileIds: x.GetRagFileIds()})
	}
	topK, maxD, minS, err := retrievalConfig(&aiplatformpb.RagQuery{RagRetrievalConfig: store.GetRagRetrievalConfig()})
	if err != nil {
		return nil, grpcError(err)
	}
	if topK == 0 && store.SimilarityTopK != nil {
		topK = int(store.GetSimilarityTopK())
	}
	if maxD == nil {
		maxD = store.VectorDistanceThreshold
	}
	hits, err := r.s.retrieve(ctx, req.GetParent(), res, strings.Join(query, "\n"), topK, maxD, minS)
	if err != nil {
		return nil, grpcError(err)
	}
	out := &aiplatformpb.AugmentPromptResponse{}
	var b strings.Builder
	q := strings.Join(query, "\n")
	for _, h := range hits {
		text, uri, title, d := h.chunk.Text, "", h.file.GetDisplayName(), h.score
		if g := h.file.GetGcsSource(); g != nil && len(g.GetUris()) > 0 {
			uri = g.GetUris()[0]
		}
		out.Facts = append(out.Facts, &aiplatformpb.Fact{Query: &q, Title: &title, Uri: &uri, Summary: &text, VectorDistance: &d})
		b.WriteString(text + "\n")
	}
	out.AugmentedPrompt = append(out.AugmentedPrompt, contents...)
	if b.Len() > 0 {
		out.AugmentedPrompt = append(out.AugmentedPrompt, &aiplatformpb.Content{Role: "user",
			Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: "Context:\n" + b.String()}}}})
	}
	return out, nil
}

func (r *ragService) CorroborateContent(context.Context, *aiplatformpb.CorroborateContentRequest) (*aiplatformpb.CorroborateContentResponse, error) {
	return nil, grpcError(apierror.Unimplemented("CorroborateContent is not served: it scores claims with Google's check grounding model, " +
		"which has no local equivalent"))
}
