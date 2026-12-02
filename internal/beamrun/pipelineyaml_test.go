package beamrun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPipelineYAMLIndex: the yaml module's index maps each template's
// lowercased name to its pipeline file, as Google's
// yaml-templates-index does; an options file (no template: section) is
// not a template, nor is a parameter's - name: line the template's name.
func TestPipelineYAMLIndex(t *testing.T) {
	classes := t.TempDir()
	files := map[string]string{
		"KafkaToBigQuery.yaml": "template:\n\n  name: \"Kafka_to_BigQuery_Yaml\"\n  category: \"STREAMING\"\n  parameters:\n    - name: \"outputDeadletterTable\"\n\npipeline:\n  transforms:\n    - type: ReadFromKafka\n",
		"MySQLToBigQuery.yaml": "template:\n  name: MySQL_To_BigQuery_Yaml\npipeline:\n  type: chain\n",
		"Other.yaml":           "template:\n  parameters:\n    - name: \"x\"\npipeline: {}\nname: nope\n",
		"options/kafka.yaml":   "options:\n  - name: kafka_read_options\n",
	}
	for f, b := range files {
		p := filepath.Join(classes, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := PipelineYAMLIndex(classes)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx) != 2 || idx["kafka_to_bigquery_yaml"] != "KafkaToBigQuery.yaml" || idx["mysql_to_bigquery_yaml"] != "MySQLToBigQuery.yaml" {
		t.Fatalf("PipelineYAMLIndex = %v", idx)
	}
	text, err := PipelineYAMLText(filepath.Dir(classes), "Kafka_to_BigQuery_Yaml")
	if err == nil {
		t.Fatalf("PipelineYAMLText read %q outside the build's classes", text)
	}
	dir := t.TempDir()
	if err := os.Rename(classes, filepath.Join(dir, "classes")); err != nil {
		t.Fatal(err)
	}
	text, err = PipelineYAMLText(dir, "Kafka_to_BigQuery_Yaml")
	if err != nil || !strings.Contains(text, "ReadFromKafka") {
		t.Fatalf("PipelineYAMLText = %q, %v", text, err)
	}
	if js := YAMLJarsFor(text); len(js) != 1 || !strings.Contains(js[0].File, "beam-sdks-java-io-expansion-service") {
		t.Fatalf("YAMLJarsFor(Kafka_to_BigQuery_Yaml) = %v; want the io expansion service", js)
	}
	// A pipeline's windowing is a WindowInto, whose Java implementation
	// Beam YAML takes from the schemaio expansion service when the
	// window's input is a Java transform's (Kafka_To_Spanner_Yaml).
	spanner := "pipeline:\n  type: chain\n  transforms:\n    - type: ReadFromKafka\n    - type: WriteToSpanner\n  windowing:\n    type: fixed\n"
	var files2 []string
	for _, j := range YAMLJarsFor(spanner) {
		files2 = append(files2, j.File)
	}
	if got := strings.Join(files2, ","); got != "beam-sdks-java-io-google-cloud-platform-expansion-service-2.78.0.jar,beam-sdks-java-io-expansion-service-2.78.0.jar,beam-sdks-java-extensions-schemaio-expansion-service-2.78.0.jar" {
		t.Fatalf("YAMLJarsFor(Kafka_To_Spanner_Yaml) = %s", got)
	}
	if _, err := PipelineYAMLText(dir, "Nope_Yaml"); err == nil {
		t.Fatal("PipelineYAMLText of an unknown template succeeded")
	}
	// Every yaml module template offered is in the module.
	for n, m := range ProvidedFlexNames {
		if strings.HasSuffix(n, "_Yaml") && m != PipelineYAMLModule {
			t.Errorf("%s is built in %s; want %s", n, m, PipelineYAMLModule)
		}
	}
}
