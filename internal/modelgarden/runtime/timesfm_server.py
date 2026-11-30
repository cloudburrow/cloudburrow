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
#
# With TIMESFM_DYNAMIC=1 it is instead the TimesFM BigQuery's AI.FORECAST,
# AI.DETECT_ANOMALIES and AI.EVALUATE run on (#2293), which the instance
# starts on their first use: an instance may also carry "context", the
# context window BigQuery's context_window argument names (the most recent
# points the model reads, 64 to 15,360), and "horizon" may be up to
# TIMESFM_HORIZON (10,000). The model is compiled for each request's
# context and horizon, as BigQuery chooses a context window per call: the
# horizon rounded up to the 128-point output patch, the continuous quantile
# head up to its 1,024 steps (TimesFM 2.5's own limit; past it the deciles
# are the main head's), and the context cut to what fits beside the
# horizon in the model's 16,384 points.
import datetime
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import timesfm
import torch

DECILES = ["p10", "p20", "p30", "p40", "p50", "p60", "p70", "p80", "p90"]
COVARIATES = ("dynamic_numerical_covariates", "dynamic_categorical_covariates", "static_numerical_covariates",
              "static_categorical_covariates", "xreg_kwargs")


class BadRequest(Exception):
    pass


# TimesFM 2.5's patch sizes and limits (timesfm_2p5_base.py): the input
# patch, the output patch, the continuous quantile head's horizon and the
# most points of context and horizon together.
INPUT_PATCH, OUTPUT_PATCH, QUANTILE_HEAD, CONTEXT_LIMIT = 32, 128, 1024, 16384
# BigQuery's context windows for TimesFM 2.5 (AI.FORECAST's context_window).
CONTEXT_WINDOWS = (64, 128, 256, 512, 1024, 2048, 4096, 8192, 15360)


def config(context: int, horizon: int):
    # The forecast configuration of TimesFM 2.5's model card.
    return timesfm.ForecastConfig(max_context=context, max_horizon=horizon, normalize_inputs=True,
                                  use_continuous_quantile_head=horizon <= QUANTILE_HEAD, force_flip_invariance=True,
                                  infer_is_positive=True, fix_quantile_crossing=True)


def load(model_dir: str, horizon: int, context: int):
    torch.set_float32_matmul_precision("high")
    model = timesfm.TimesFM_2p5_200M_torch.from_pretrained(model_dir, torch_compile=False)
    model.compile(config(context, horizon))
    return model


def plan(points: int, context, horizon: int):
    """The compiled context and horizon of one dynamic instance."""
    if context is None:
        context = next((w for w in CONTEXT_WINDOWS if w >= points), CONTEXT_WINDOWS[-1])
    h = -(-horizon // OUTPUT_PATCH) * OUTPUT_PATCH
    c = min(context, (CONTEXT_LIMIT - h) // INPUT_PATCH * INPUT_PATCH)
    return c, h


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
    dynamic = os.environ.get("TIMESFM_DYNAMIC") == "1"
    model = load(sys.argv[1], OUTPUT_PATCH if dynamic else max_horizon, CONTEXT_WINDOWS[0] if dynamic else context)
    lock = threading.Lock()
    health, predict = os.environ.get("AIP_HEALTH_ROUTE", "/health"), os.environ.get("AIP_PREDICT_ROUTE", "/predict")

    def forecast(instances):
        if not isinstance(instances, list) or not instances:
            raise BadRequest("instances must be a non-empty list")
        series, horizons, contexts = [], [], []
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
            c = inst.get("context") if dynamic else None
            if c is not None and (not isinstance(c, int) or isinstance(c, bool) or c < 1):
                raise BadRequest(f"instances[{i}].context must be a positive integer")
            series.append(x)
            horizons.append(h)
            contexts.append(c)
        results = [None] * len(series)
        if dynamic:
            # One compiled model a context and horizon, as each series
            # has its own context window.
            groups = {}
            for i, x in enumerate(series):
                groups.setdefault(plan(len(x), contexts[i], horizons[i]), []).append(i)
            with lock:
                for (c, h), idx in sorted(groups.items()):
                    model.compile(config(c, h))
                    points, quantiles = model.forecast(horizon=max(horizons[i] for i in idx), inputs=[series[i] for i in idx])
                    for k, i in enumerate(idx):
                        results[i] = (points[k], quantiles[k])
        else:
            points, quantiles = model.forecast(horizon=max(horizons), inputs=series)
            results = [(points[i], quantiles[i]) for i in range(len(series))]
        out = []
        for i, inst in enumerate(instances):
            h = horizons[i]
            pts, qs = results[i]
            p = {"point_forecast": pts[:h].tolist(), "mean": qs[:h, 0].tolist()}
            for j, name in enumerate(DECILES):
                p[name] = qs[:h, j + 1].tolist()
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
