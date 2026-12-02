package mql

import (
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestSampleStage (#2266): $sample answers size distinct documents of its
// input (all of them when there are fewer), and refuses a bad
// specification with MongoDB's codes.
func TestSampleStage(t *testing.T) {
	var docs []bson.D
	for i := range 10 {
		docs = append(docs, bson.D{{Key: "_id", Value: int32(i)}})
	}
	out, err := runPipeline(nil, docs, arr(t, `[{"$sample": {"size": 4}}]`))
	if err != nil || len(out) != 4 {
		t.Fatalf("$sample size 4 = %v, %v", out, err)
	}
	seen := map[any]bool{}
	for _, d := range out {
		if seen[d[0].Value] {
			t.Errorf("$sample answered %v twice", d[0].Value)
		}
		seen[d[0].Value] = true
	}
	if out, err := runPipeline(nil, docs, arr(t, `[{"$sample": {"size": 50}}]`)); err != nil || len(out) != 10 {
		t.Errorf("$sample size 50 of 10 = %d documents, %v", len(out), err)
	}
	for spec, code := range map[string]int32{`1`: 28745, `{}`: 28749, `{"size": "x"}`: 28746,
		`{"size": -1}`: 28747, `{"size": 1, "n": 2}`: 28748} {
		_, err := runPipeline(nil, docs, arr(t, `[{"$sample": `+spec+`}]`))
		var me *mongoError
		if !errors.As(err, &me) || me.Code != code {
			t.Errorf("$sample %s = %v; want code %d", spec, err, code)
		}
	}
}
