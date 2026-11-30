package monitoring

import (
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
)

// AlloyDB AI's node/mlintegration/* metrics (#2285), from the model
// gateway's counts of the calls each node's google_ml_integration made
// (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b, read 2026-11-29:
// BETA, on alloydb.googleapis.com/InstanceNode, sampled every 60 s).
const (
	AlloyDBMLModelCalls       = AlloyDBPrefix + "node/mlintegration/model_call_count"
	AlloyDBMLModelErrors      = AlloyDBPrefix + "node/mlintegration/model_error_count"
	AlloyDBMLFunctionCalls    = AlloyDBPrefix + "node/mlintegration/prediction_function_call_count"
	AlloyDBMLFunctionLatency  = AlloyDBPrefix + "node/mlintegration/prediction_function_latencies"
	AlloyDBMLRegisteredModels = AlloyDBPrefix + "node/mlintegration/registered_models"
)

// AlloyDBMLCount is one label set's cumulative count.
type AlloyDBMLCount struct {
	Provider, ModelType, QualifiedName, ErrorCode string
	Count                                         int64
}

// AlloyDBMLFunction is one prediction function's cumulative calls and
// latency distribution (ms), by model.
type AlloyDBMLFunction struct {
	Function, Model string
	Calls           int64
	Hist            AlloyDBHistogram
}

// AlloyDBMLModel is one registered model.
type AlloyDBMLModel struct {
	ModelID, Provider, ModelType, QualifiedName, Database string
}

// AlloyDBML is one node's model calls (cumulative since the gateway
// started) and registered models.
type AlloyDBML struct {
	Calls, Errors []AlloyDBMLCount
	// Functions are the prediction functions' calls, by function (Model
	// ""), and their latencies, by function and model.
	Functions, Latencies []AlloyDBMLFunction
	Models               []AlloyDBMLModel
}

func init() {
	alloyDBDescriptors = append(alloyDBDescriptors,
		alloyDBDescriptor{AlloyDBMLModelCalls, "Model call count", "Number of requests sent to model providers.", "1", AlloyDBNodeResource, delta, tInt,
			[]string{"provider", "model_type", "model_qualified_name"}},
		alloyDBDescriptor{AlloyDBMLModelErrors, "Model error count", "Number of errors from model providers during inference.", "1", AlloyDBNodeResource, delta, tInt,
			[]string{"error_code", "provider", "model_type", "model_qualified_name"}},
		alloyDBDescriptor{AlloyDBMLFunctionCalls, "Prediction function call count", "Number of AlloyDB AI prediction function calls.", "1", AlloyDBNodeResource, delta, tInt,
			[]string{"function_name"}},
		alloyDBDescriptor{AlloyDBMLFunctionLatency, "Prediction function latencies", "Latency distribution of prediction functions.", "ms", AlloyDBNodeResource, delta, metricDist,
			[]string{"function_name", "model_name"}},
		alloyDBDescriptor{AlloyDBMLRegisteredModels, "Registered models", "Number of models registered in the database.", "1", AlloyDBNodeResource, gauge, tInt,
			[]string{"model_qualified_name", "model_type", "provider", "model_id", "database"}},
	)
	for i := range alloyDBDescriptors {
		alloyDBDescriptorByType[alloyDBDescriptors[i].typ] = &alloyDBDescriptors[i]
	}
}

// mlLocked records a node's model calls: the counts' deltas against
// prev's (all of them with no earlier reading, as the gateway's counts
// start at zero) and the registered models. The caller holds mu.
func (b *AlloyDBBuiltin) mlLocked(in, prev AlloyDBInstance, had bool, nr *monitoredres.MonitoredResource,
	at, span *monitoringpb.TimeInterval, counting bool) {
	for _, m := range in.ML.Models {
		b.add(AlloyDBMLRegisteredModels, map[string]string{"model_qualified_name": m.QualifiedName, "model_type": m.ModelType,
			"provider": m.Provider, "model_id": m.ModelID, "database": m.Database}, clone(nr), at, int64Value(1))
	}
	if !counting {
		return
	}
	var old AlloyDBML
	if had && prev.HasML && prev.NodeID == in.NodeID {
		old = prev.ML
	}
	countKey := func(c AlloyDBMLCount) string {
		return c.Provider + "\x00" + c.ModelType + "\x00" + c.QualifiedName + "\x00" + c.ErrorCode
	}
	deltas := func(metric string, cur, before []AlloyDBMLCount, errors bool) {
		was := map[string]int64{}
		for _, c := range before {
			was[countKey(c)] = c.Count
		}
		for _, c := range cur {
			d := c.Count - was[countKey(c)]
			if d <= 0 {
				continue
			}
			l := map[string]string{"provider": c.Provider, "model_type": c.ModelType, "model_qualified_name": c.QualifiedName}
			if errors {
				l["error_code"] = c.ErrorCode
			}
			b.add(metric, l, clone(nr), span, int64Value(d))
		}
	}
	deltas(AlloyDBMLModelCalls, in.ML.Calls, old.Calls, false)
	deltas(AlloyDBMLModelErrors, in.ML.Errors, old.Errors, true)
	fnWas := map[string]int64{}
	for _, f := range old.Functions {
		fnWas[f.Function] = f.Calls
	}
	for _, f := range in.ML.Functions {
		if d := f.Calls - fnWas[f.Function]; d > 0 {
			b.add(AlloyDBMLFunctionCalls, map[string]string{"function_name": f.Function}, clone(nr), span, int64Value(d))
		}
	}
	latWas := map[string]AlloyDBHistogram{}
	for _, f := range old.Latencies {
		latWas[f.Function+"\x00"+f.Model] = f.Hist
	}
	for _, f := range in.ML.Latencies {
		if d := histDelta(f.Hist, latWas[f.Function+"\x00"+f.Model]); d != nil {
			b.add(AlloyDBMLFunctionLatency, map[string]string{"function_name": f.Function, "model_name": f.Model}, clone(nr), span, distValue(d))
		}
	}
}
