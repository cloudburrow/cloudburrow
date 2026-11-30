# CloudBurrow Model Garden serving runtime (#2288), Apache-2.0.
#
# Serves a TimesFM 2.5 checkpoint (google/timesfm-2.5-200m-pytorch) through
# Google's timesfm package on PyTorch's CPU build, with the request and
# answer shapes of Model Garden's TimesFM serving container (Google's
# model_garden_timesfm_2_0_deployment_on_vertex notebook):
#
#   POST $AIP_PREDICT_ROUTE {"instances": [{"input": [...], "horizon": n,
#   "timestamp": [...], "timestamp_format": "%Y-%m-%d"}, ...]} answers
#   {"predictions": [{"point_forecast": [...], "mean": [...], "p10": [...],
#   ..., "p90": [...], "timestamp": [...]}, ...]}, one per instance: the
#   point forecast (the median), the mean and the deciles of each of the
#   horizon's steps, and with timestamps the forecast's own.
#
# As on Model Garden, the deployment's TIMESFM_HORIZON (128) is the most
# an instance may ask for and its default, and TIMESFM_CONTEXT (512) the
# most points of an input the model reads, its latest ones. Covariates
# (the dynamic_* and static_* fields, xreg_kwargs) are refused: the
# container fits them with an XReg model this runtime does not run.
# GET $AIP_HEALTH_ROUTE answers once the model is loaded.
import datetime
import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import timesfm
import torch

DECILES = ["p10", "p20", "p30", "p40", "p50", "p60", "p70", "p80", "p90"]
COVARIATES = ("dynamic_numerical_covariates", "dynamic_categorical_covariates", "static_numerical_covariates",
              "static_categorical_covariates", "xreg_kwargs")


class BadRequest(Exception):
    pass


def load(model_dir: str, horizon: int, context: int):
    torch.set_float32_matmul_precision("high")
    model = timesfm.TimesFM_2p5_200M_torch.from_pretrained(model_dir, torch_compile=False)
    # The forecast configuration of TimesFM 2.5's model card.
    model.compile(timesfm.ForecastConfig(max_context=context, max_horizon=horizon, normalize_inputs=True,
                                         use_continuous_quantile_head=True, force_flip_invariance=True,
                                         infer_is_positive=True, fix_quantile_crossing=True))
    return model


def future_timestamps(stamps, fmt, n):
    def parse(s):
        if not isinstance(s, str):
            raise BadRequest("timestamp must be a list of strings")
        try:
            return datetime.datetime.strptime(s, fmt) if fmt else datetime.datetime.fromisoformat(s)
        except ValueError as e:
            raise BadRequest(f"timestamp {s!r}: {e}") from None

    ts = [parse(s) for s in stamps]
    if len(ts) < 2:
        raise BadRequest("timestamp needs at least two values to give the series' frequency")
    steps = sorted(b - a for a, b in zip(ts, ts[1:]))
    step = steps[len(steps) // 2]
    if step <= datetime.timedelta(0):
        raise BadRequest("timestamp must be increasing")
    out = [ts[-1] + step * (k + 1) for k in range(n)]
    return [t.strftime(fmt) if fmt else t.isoformat() for t in out]


def main() -> None:
    max_horizon = int(os.environ.get("TIMESFM_HORIZON", "128"))
    context = int(os.environ.get("TIMESFM_CONTEXT", "512"))
    model = load(sys.argv[1], max_horizon, context)
    health, predict = os.environ.get("AIP_HEALTH_ROUTE", "/health"), os.environ.get("AIP_PREDICT_ROUTE", "/predict")

    def forecast(instances):
        if not isinstance(instances, list) or not instances:
            raise BadRequest("instances must be a non-empty list")
        series, horizons = [], []
        for i, inst in enumerate(instances):
            if not isinstance(inst, dict) or not isinstance(inst.get("input"), list):
                raise BadRequest(f"instances[{i}].input is required: a list of numbers")
            for k in COVARIATES:
                if k in inst:
                    raise BadRequest(f"instances[{i}].{k}: forecasting with covariates is not served")
            try:
                x = np.array([np.nan if v is None else float(v) for v in inst["input"]], dtype=np.float64)
            except (TypeError, ValueError):
                raise BadRequest(f"instances[{i}].input must be a list of numbers") from None
            if np.count_nonzero(~np.isnan(x)) < 1:
                raise BadRequest(f"instances[{i}].input has no values")
            h = inst.get("horizon", max_horizon)
            if not isinstance(h, int) or isinstance(h, bool) or h < 1 or h > max_horizon:
                raise BadRequest(f"instances[{i}].horizon must be an integer from 1 to {max_horizon}, the deployment's horizon")
            series.append(x)
            horizons.append(h)
        points, quantiles = model.forecast(horizon=max(horizons), inputs=series)
        out = []
        for i, inst in enumerate(instances):
            h = horizons[i]
            p = {"point_forecast": points[i, :h].tolist(), "mean": quantiles[i, :h, 0].tolist()}
            for j, name in enumerate(DECILES):
                p[name] = quantiles[i, :h, j + 1].tolist()
            if inst.get("timestamp") is not None:
                if not isinstance(inst["timestamp"], list):
                    raise BadRequest(f"instances[{i}].timestamp must be a list of strings")
                p["timestamp"] = future_timestamps(inst["timestamp"], inst.get("timestamp_format"), h)
            out.append(p)
        return out

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def reply(self, status, body):
            data = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            if self.path == health:
                self.reply(200, {})
            else:
                self.reply(404, {"error": "not found"})

        def do_POST(self):
            if self.path != predict:
                self.reply(404, {"error": "not found"})
                return
            try:
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
                if not isinstance(body, dict):
                    raise BadRequest("the body must be a JSON object")
                self.reply(200, {"predictions": forecast(body.get("instances"))})
            except (BadRequest, json.JSONDecodeError) as e:
                self.reply(400, {"error": str(e)})
            except Exception as e:  # the model's own failure
                self.reply(500, {"error": f"{type(e).__name__}: {e}"})

    print(f"cloudburrow: serving TimesFM on port {os.environ['AIP_HTTP_PORT']}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", int(os.environ["AIP_HTTP_PORT"])), Handler).serve_forever()


if __name__ == "__main__":
    main()
