# CloudBurrow Model Garden serving runtime (#2295), Apache-2.0.
#
# Serves TabFM (google/tabfm-1.0.0-pytorch or -1.1.0-pytorch, under the
# TabFM Non-Commercial License v1.0, downloaded only after the end user
# accepted it: fetch_pinned.py) through tabfm 1.0.1's PyTorch loader and
# its scikit-learn TabFMClassifier and TabFMRegressor (Apache-2.0), for
# BigQuery's AI.EVALUATE TabFM form (internal/bigqueryfront's
# aievaluatetabfm.go).
#
#   POST /predict {"task": "classification" | "regression", "columns":
#     [...], "types": [...], "train": [[...], ...], "label": [...], "test":
#     [[...], ...], "n_estimators": k}
#   answers {"predictions": [...]}, one a test row: its class (a string)
#   or its value.
#
# columns are the feature columns, types their BigQuery types (STRING and
# BOOL are categorical, the rest numeric; null is a missing value), train
# and test the rows' values in that order, label the training rows'
# labels (strings for classification), and n_estimators AI.EVALUATE's
# n_ensembles. The model reads the training rows in context: nothing is
# trained.
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import pandas as pd

NUMERIC = {"INT64", "FLOAT64", "NUMERIC", "BIGNUMERIC"}
CATEGORICAL = {"STRING", "BOOL"}


class BadRequest(Exception):
    pass


def frame(columns, types, rows, what):
    if not isinstance(rows, list) or not all(isinstance(r, list) and len(r) == len(columns) for r in rows):
        raise BadRequest(f"`{what}` must be rows of {len(columns)} values")
    data = {}
    for j, (c, t) in enumerate(zip(columns, types)):
        col = [r[j] for r in rows]
        if t in NUMERIC:
            data[c] = pd.Series([np.nan if v is None else float(v) for v in col], dtype="float64")
        else:
            data[c] = pd.Series([None if v is None else str(v) for v in col], dtype="object")
    return pd.DataFrame(data, columns=columns)


def main() -> None:
    import torch
    from tabfm import TabFMClassifier, TabFMRegressor
    from tabfm import tabfm_v1_0_0_pytorch as tabfm_pt

    torch.set_num_threads(max(1, os.cpu_count() or 1))
    root = sys.argv[1]
    models = {task: tabfm_pt.load(model_type=task, checkpoint_path=root, device="cpu")
              for task in ("classification", "regression")}
    lock = threading.Lock()

    def predict(body):
        task = body.get("task")
        if task not in models:
            raise BadRequest("`task` must be classification or regression")
        columns, types = body.get("columns"), body.get("types")
        if not isinstance(columns, list) or not isinstance(types, list) or len(columns) != len(types) or not columns:
            raise BadRequest("`columns` and `types` must name the same feature columns")
        for t in types:
            if t not in NUMERIC | CATEGORICAL:
                raise BadRequest(f"feature type {t} is not STRING, BOOL, INT64, FLOAT64, NUMERIC or BIGNUMERIC")
        k = body.get("n_estimators", 4)
        if not isinstance(k, int) or isinstance(k, bool) or not 1 <= k <= 32:
            raise BadRequest("`n_estimators` must be an integer from 1 to 32")
        x_train = frame(columns, types, body.get("train"), "train")
        x_test = frame(columns, types, body.get("test"), "test")
        label = body.get("label")
        if not isinstance(label, list) or len(label) != len(x_train) or not label:
            raise BadRequest("`label` must give every training row's label")
        with lock:
            if task == "classification":
                est = TabFMClassifier(model=models[task], n_estimators=k)
                est.fit(x_train, np.array([str(v) for v in label], dtype=object))
                return [str(v) for v in est.predict(x_test)] if len(x_test) else []
            est = TabFMRegressor(model=models[task], n_estimators=k)
            est.fit(x_train, np.array([float(v) for v in label], dtype=np.float64))
            return [float(v) for v in np.asarray(est.predict(x_test))] if len(x_test) else []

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
                if not isinstance(body, dict):
                    raise BadRequest("the request must be an object")
                self.reply(200, {"predictions": predict(body)})
            except (BadRequest, json.JSONDecodeError) as e:
                self.reply(400, {"error": str(e)})
            except Exception as e:  # the model's own failure
                self.reply(500, {"error": f"{type(e).__name__}: {e}"})

    print(f"cloudburrow: serving TabFM on port {os.environ['AIP_HTTP_PORT']}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", int(os.environ["AIP_HTTP_PORT"])), Handler).serve_forever()


if __name__ == "__main__":
    main()
