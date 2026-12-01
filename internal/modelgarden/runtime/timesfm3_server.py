# CloudBurrow Model Garden serving runtime (#2295), Apache-2.0.
#
# Serves TimesFM 3.0 (google/timesfm-3.0-pytorch, under the TimesFM
# Non-Commercial License v1.0, downloaded only after the end user accepted
# it: fetch_pinned.py) through timesfm 3.0.2's timesfm3 package
# (Apache-2.0), for BigQuery's AI.FORECAST, AI.DETECT_ANOMALIES and
# AI.EVALUATE with model => 'TimesFM 3.0' and AI.FORECAST's multivariate
# form (internal/bigqueryfront's aiforecast3.go).
#
#   POST /predict {"instances": [{"targets": [[...], ...], "horizon": h,
#     "past_covariates": [[...], ...], "future_covariates": [[...], ...]}]}
#   answers {"predictions": [{"point_forecast": [[...], ...], "p10":
#     [[...], ...], ..., "p90": [[...], ...]}]}, one a instance, one row a
#   target, h steps each.
#
# targets are the series' target columns over its context (null for
# NULL, which timesfm3 interpolates), past_covariates the past-only
# covariates over the same points, and future_covariates the covariates
# known ahead, over the context and the horizon. Every instance of a
# request has the same number of targets and covariates, as one
# AI.FORECAST call's series do. The forecast is TimesFM3Forecaster's
# predict_batch with its defaults; its point forecast is the median.
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np

DECILES = [0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9]


class BadRequest(Exception):
    pass


def matrix(i, name, v, width=None):
    if not isinstance(v, list) or not v or not all(isinstance(r, list) for r in v):
        raise BadRequest(f"Instance {i}: `{name}` must be a list of lists of numbers")
    out = []
    for r in v:
        if width is not None and len(r) != width:
            raise BadRequest(f"Instance {i}: each row of `{name}` must have {width} points, not {len(r)}")
        row = []
        for x in r:
            if x is None:
                row.append(np.nan)
            elif isinstance(x, bool) or not isinstance(x, (int, float)):
                raise BadRequest(f"Instance {i}: `{name}` must hold numbers")
            else:
                row.append(float(x))
        out.append(row)
    return np.array(out, dtype=np.float32)


def main() -> None:
    import torch
    from timesfm3 import TimesFM3Forecaster

    torch.set_num_threads(max(1, os.cpu_count() or 1))
    model = TimesFM3Forecaster.from_pretrained(sys.argv[1], device="cpu", local_files_only=True)
    quantiles = list(model.config.quantiles)
    index = []
    for q in DECILES:
        hit = [k for k, x in enumerate(quantiles) if abs(float(x) - q) < 1e-6]
        if not hit:
            raise SystemExit(f"cloudburrow: the checkpoint's quantiles {quantiles} have no {q}")
        index.append(hit[0])
    lock = threading.Lock()
    max_horizon = int(os.environ.get("TIMESFM_HORIZON", "10000"))

    def forecast(instances):
        if not isinstance(instances, list) or not instances:
            raise BadRequest("Received `instances` not a list.")
        parsed = []
        for i, inst in enumerate(instances):
            if not isinstance(inst, dict):
                raise BadRequest(f"Instance {i}: must be an object")
            h = inst.get("horizon")
            if not isinstance(h, int) or isinstance(h, bool) or h < 1 or h > max_horizon:
                raise BadRequest(f"Instance {i}: `horizon` must be an integer from 1 to {max_horizon}")
            tg = matrix(i, "targets", inst.get("targets"))
            n = tg.shape[1]
            if n < 2 or not np.isfinite(tg).any():
                raise BadRequest(f"Instance {i}: `targets` needs at least two points and a value")
            po = matrix(i, "past_covariates", inst["past_covariates"], n) if inst.get("past_covariates") else None
            pf = matrix(i, "future_covariates", inst["future_covariates"], n + h) if inst.get("future_covariates") else None
            parsed.append((tg, po, pf, h))
        shape = {(p[0].shape[0], None if p[1] is None else p[1].shape[0], None if p[2] is None else p[2].shape[0]) for p in parsed}
        if len(shape) != 1:
            raise BadRequest("All instances must have the same number of targets and covariates.")
        groups = {}
        for k, p in enumerate(parsed):
            groups.setdefault(p[3], []).append(k)
        results = [None] * len(parsed)
        with lock:
            for h, idx in sorted(groups.items()):
                outs = model.predict_batch(
                    contexts=[parsed[k][0] for k in idx], horizon=h,
                    past_only_covariates=[parsed[k][1] for k in idx],
                    past_future_covariates=[parsed[k][2] for k in idx],
                    return_quantiles=True)
                for k, o in zip(idx, outs):
                    results[k] = o
        out = []
        for k, o in enumerate(results):
            h = parsed[k][3]
            q = np.asarray(o.quantiles)  # targets x horizon x quantiles
            p = {"point_forecast": np.asarray(o.forecast)[:, :h].tolist()}
            for j, q_index in enumerate(index):
                p[f"p{(j + 1) * 10}"] = q[:, :h, q_index].tolist()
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
            self.reply(200, {}) if self.path == "/health" else self.reply(404, {"error": "not found"})

        def do_POST(self):
            if self.path != "/predict":
                self.reply(404, {"error": "not found"})
                return
            try:
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
                if not isinstance(body, dict) or "instances" not in body:
                    raise BadRequest('Request must contain "instances" as a top-level key.')
                self.reply(200, {"predictions": forecast(body["instances"])})
            except (BadRequest, json.JSONDecodeError) as e:
                self.reply(400, {"error": str(e)})
            except Exception as e:  # the model's own failure
                self.reply(500, {"error": f"{type(e).__name__}: {e}"})

    print(f"cloudburrow: serving TimesFM 3.0 on port {os.environ['AIP_HTTP_PORT']}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", int(os.environ["AIP_HTTP_PORT"])), Handler).serve_forever()


if __name__ == "__main__":
    main()
