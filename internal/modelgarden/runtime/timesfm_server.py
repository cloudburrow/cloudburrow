# CloudBurrow Model Garden serving runtime (#2288, #2292), Apache-2.0.
#
# Serves a TimesFM checkpoint with the request and answer of Model Garden's
# TimesFM serving container, whose source Google publishes
# (vertex-ai-samples, notebooks/community/model_garden/docker_source_codes/
# model_oss/timesfm/predictor.py) and whose notebooks
# (model_garden_timesfm_deployment_on_vertex,
# model_garden_timesfm_2_0_deployment_on_vertex) document it:
#
#   POST $AIP_PREDICT_ROUTE {"instances": [{"input": [...], "freq": 0,
#   "horizon": n, "timestamp": [...], "timestamp_format": "%Y-%m-%d",
#   "dynamic_numerical_covariates": {...}, "dynamic_categorical_covariates":
#   {...}, "static_numerical_covariates": {...},
#   "static_categorical_covariates": {...}, "xreg_kwargs": {...}}, ...]}
#   answers {"predictions": [{"point_forecast": [...], "mean": [...],
#   "p10": [...], ..., "p90": [...], "timestamp": [...]}, ...]}, one per
#   instance.
#
# As in that predictor: an input has at least two points; timestamps are
# ISO 8601, missing ones are filled in by linear interpolation, and they
# give the forecast's own timestamps (formatted with timestamp_format) and,
# without freq, the frequency (0 up to daily, 1 up to monthly, 2 beyond);
# the deployment's TIMESFM_HORIZON is the most an instance may ask for and
# its default. With covariates (every instance the same names) the model's
# forecast_with_covariates (TimesFM plus an in-context XReg linear model,
# timesfm's xreg_lib on JAX) answers point_forecast only, its horizon the
# dynamic covariates' length past the input's; xreg_kwargs are its
# keyword arguments. GET $AIP_HEALTH_ROUTE answers once the model is
# loaded.
#
# RUNTIME names the checkpoint's module:
#
#   - timesfm: TimesFM 2.5 (google/timesfm-2.5-200m-pytorch) through
#     timesfm 3.0.2's TimesFM_2p5_200M_torch. It has no frequency input:
#     freq is read and checked, and unused.
#   - timesfm-v1: TimesFM 1.0 (google/timesfm-1.0-200m-pytorch: 20 layers,
#     positional embeddings, a 512-point context) and 2.0
#     (google/timesfm-2.0-500m-pytorch: 50 layers, none, up to 2,048
#     points), told apart by the checkpoint's layers, through timesfm
#     1.3.0's TimesFmTorch, the package's last release with those models.
#     The point forecast is the mean, as the container's is.
#
# With TIMESFM_DYNAMIC=1 (TimesFM 2.5 only) it is instead the TimesFM
# BigQuery's AI.FORECAST, AI.DETECT_ANOMALIES and AI.EVALUATE run on
# (#2293), which the instance starts on their first use: an instance may
# also carry "context", the context window BigQuery's context_window
# argument names (the most recent points the model reads, 64 to 15,360),
# and "horizon" may be up to TIMESFM_HORIZON (10,000). The model is
# compiled for each request's context and horizon, as BigQuery chooses a
# context window per call: the horizon rounded up to the 128-point output
# patch, the continuous quantile head up to its 1,024 steps (TimesFM 2.5's
# own limit; past it the deciles are the main head's), and the context cut
# to what fits beside the horizon in the model's 16,384 points.
import datetime
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import torch

DECILES = ["p10", "p20", "p30", "p40", "p50", "p60", "p70", "p80", "p90"]
STATIC = ("static_numerical_covariates", "static_categorical_covariates")
DYNAMIC = ("dynamic_numerical_covariates", "dynamic_categorical_covariates")
# forecast_with_covariates' keyword arguments, for xreg_kwargs: timesfm
# 3.0.2's (TimesFM 2.5) and 1.3.0's, which also takes window_size and
# forecast_context_len.
XREG_KWARGS = {"xreg_mode", "normalize_xreg_target_per_input", "ridge", "max_rows_per_col", "force_on_cpu"}
XREG_KWARGS_V1 = XREG_KWARGS | {"window_size", "forecast_context_len"}


class BadRequest(Exception):
    pass


# TimesFM 2.5's patch sizes and limits (timesfm_2p5_base.py): the input
# patch, the output patch, the continuous quantile head's horizon and the
# most points of context and horizon together. TimesFM 1.0 and 2.0 have the
# same patches.
INPUT_PATCH, OUTPUT_PATCH, QUANTILE_HEAD, CONTEXT_LIMIT = 32, 128, 1024, 16384
# BigQuery's context windows for TimesFM 2.5 (AI.FORECAST's context_window).
CONTEXT_WINDOWS = (64, 128, 256, 512, 1024, 2048, 4096, 8192, 15360)


def round_up(n: int, patch: int) -> int:
    return -(-n // patch) * patch


class TimesFM25:
    """TimesFM 2.5 through timesfm 3.0.2."""

    xreg_kwargs = XREG_KWARGS

    def __init__(self, model_dir: str, horizon: int, context: int):
        import timesfm

        self.timesfm = timesfm
        torch.set_float32_matmul_precision("high")
        self.model = timesfm.TimesFM_2p5_200M_torch.from_pretrained(model_dir, torch_compile=False)
        self.context, self.horizon = context, horizon
        self.compiled = None
        self.compile(context, horizon, False)

    def compile(self, context: int, horizon: int, backcast: bool):
        # The forecast configuration of TimesFM 2.5's model card; XReg needs
        # the backcast.
        if self.compiled == (context, horizon, backcast):
            return
        self.model.compile(self.timesfm.ForecastConfig(
            max_context=context, max_horizon=horizon, normalize_inputs=True,
            use_continuous_quantile_head=horizon <= QUANTILE_HEAD, force_flip_invariance=True,
            infer_is_positive=True, fix_quantile_crossing=True, return_backcast=backcast))
        self.compiled = (context, horizon, backcast)

    def forecast(self, series, freqs, horizon, context=None, compiled_horizon=None):
        self.compile(context or self.context, compiled_horizon or self.horizon, False)
        points, quantiles = self.model.forecast(horizon=horizon, inputs=series)
        return points, quantiles

    def with_covariates(self, series, freqs, covariates, kwargs):
        self.compile(self.context, self.horizon, True)
        points, _ = self.model.forecast_with_covariates(inputs=series, **covariates, **kwargs)
        return points


class TimesFMV1:
    """TimesFM 1.0 and 2.0 through timesfm 1.3.0."""

    xreg_kwargs = XREG_KWARGS_V1

    def __init__(self, model_dir: str, horizon: int, context: int):
        import timesfm

        ckpt = os.path.join(model_dir, "torch_model.ckpt")
        state = torch.load(ckpt, weights_only=True, map_location="cpu")
        layers = 1 + max(int(k.split(".")[2]) for k in state if k.startswith("stacked_transformer.layers."))
        del state
        if layers == 20:
            # TimesFM 1.0 (timesfm-1.0-200m): positional embeddings and the
            # 512-point context it was trained with, as the container has.
            name, pos, context = "TimesFM 1.0", True, 512
        elif layers == 50:
            # TimesFM 2.0 (timesfm-2.0-500m): no positional embeddings, a
            # context of up to 2,048 points.
            name, pos = "TimesFM 2.0", False
            if context > 2048:
                raise SystemExit(f"cloudburrow: TIMESFM_CONTEXT {context} is past TimesFM 2.0's 2,048 points")
        else:
            raise SystemExit(f"cloudburrow: {ckpt} has {layers} layers: neither TimesFM 1.0 (20) nor 2.0 (50)")
        hparams = timesfm.TimesFmHparams(backend="cpu", per_core_batch_size=32, context_len=context,
                                         horizon_len=round_up(horizon, OUTPUT_PATCH), num_layers=layers,
                                         use_positional_embedding=pos, point_forecast_mode="mean")
        self.model = timesfm.TimesFm(hparams=hparams, checkpoint=timesfm.TimesFmCheckpoint(version="torch", path=ckpt))
        print(f"cloudburrow: loaded {name} ({layers} layers, context {context})", flush=True)

    def forecast(self, series, freqs, horizon, context=None, compiled_horizon=None):
        return self.model.forecast(inputs=series, freq=freqs)

    def with_covariates(self, series, freqs, covariates, kwargs):
        points, _ = self.model.forecast_with_covariates(inputs=series, freq=freqs, **covariates, **kwargs)
        return points


def plan(points: int, context, horizon: int):
    """The compiled context and horizon of one dynamic instance."""
    if context is None:
        context = next((w for w in CONTEXT_WINDOWS if w >= points), CONTEXT_WINDOWS[-1])
    h = round_up(horizon, OUTPUT_PATCH)
    c = min(context, (CONTEXT_LIMIT - h) // INPUT_PATCH * INPUT_PATCH)
    return c, h


def parse_timestamps(i, stamps, n):
    if not isinstance(stamps, list) or len(stamps) != n:
        raise BadRequest(f"Instance {i}: `timestamp` if given must be a list of the same length as `input`.")
    out = []
    for s in stamps:
        if not isinstance(s, str):
            raise BadRequest(f"Instance {i}: `timestamp` must be a list of ISO 8601 strings")
        try:
            out.append(datetime.datetime.fromisoformat(s))
        except ValueError as e:
            raise BadRequest(f"Instance {i}: timestamp {s!r}: {e}") from None
    return out


def gcd_timelapse(a, b):
    while b:
        a, b = b, a % b
    return a


def interpolate_missing(i, ts, values):
    """The container's _linear_interpolate_missing_timepoints: the series on
    the greatest common step of its timestamps, missing points linearly
    interpolated."""
    if len(ts) < 3:
        if len(ts) == 2 and ts[1] <= ts[0]:
            raise BadRequest(f"Instance {i}: Timestamps must be in ascending order.")
        return ts, values, False
    step = ts[1] - ts[0]
    for a, b in zip(ts, ts[1:]):
        if b - a <= datetime.timedelta(0):
            raise BadRequest(f"Instance {i}: Timestamps must be in ascending order.")
        step = gcd_timelapse(step, b - a)
    if all(b - a == step for a, b in zip(ts, ts[1:])):
        return ts, values, False
    new_ts, new_values = [], []
    for k in range(len(ts) - 1):
        new_ts.append(ts[k])
        new_values.append(values[k])
        n = int((ts[k + 1] - ts[k]) / step + 0.5)
        for j in range(1, n):
            new_ts.append(ts[k] + j * step)
            new_values.append(values[k] + (values[k + 1] - values[k]) * j / n)
    new_ts.append(ts[-1])
    new_values.append(values[-1])
    return new_ts, new_values, True


def freq_of(ts) -> int:
    # The container's _datetime_to_freq, from the first two timestamps.
    days = (ts[1] - ts[0]).days
    return 0 if days <= 1 else 1 if days <= 31 else 2


def main() -> None:
    max_horizon = int(os.environ.get("TIMESFM_HORIZON", "128"))
    context = int(os.environ.get("TIMESFM_CONTEXT", "512"))
    dynamic = os.environ.get("TIMESFM_DYNAMIC") == "1"
    v1 = os.environ.get("RUNTIME") == "timesfm-v1"
    if v1:
        model = TimesFMV1(sys.argv[1], max_horizon, context)
    else:
        model = TimesFM25(sys.argv[1], OUTPUT_PATCH if dynamic else max_horizon, CONTEXT_WINDOWS[0] if dynamic else context)
    lock = threading.Lock()
    health, predict = os.environ.get("AIP_HEALTH_ROUTE", "/health"), os.environ.get("AIP_PREDICT_ROUTE", "/predict")

    def number(i, v):
        if v is None:
            return np.nan
        if isinstance(v, bool) or not isinstance(v, (int, float)):
            raise BadRequest(f"Instance {i}: `input` must be a list of numbers")
        return float(v)

    def forecast(instances):
        if not isinstance(instances, list) or not instances:
            raise BadRequest(f"Received `instances` not a list. Got {type(instances).__name__}")
        series, freqs, horizons, contexts, stamps, formats = [], [], [], [], [], []
        covariates = {k: {} for k in STATIC + DYNAMIC}
        xreg_kwargs, missing = None, False
        for i, inst in enumerate(instances):
            if not isinstance(inst, dict) or not isinstance(inst.get("input"), list) or len(inst["input"]) < 2:
                raise BadRequest(f"Instance {i}: Invalid datatype. Each input example must have `input` key mapped to a "
                                 "list of time-series forecast context with length > 1.")
            values = [number(i, v) for v in inst["input"]]
            if not np.isfinite(values).any():
                raise BadRequest(f"Instance {i}: `input` has no values")
            ts = None
            if inst.get("timestamp") is not None:
                ts = parse_timestamps(i, inst["timestamp"], len(values))
                ts, values, filled = interpolate_missing(i, ts, values)
                missing = missing or filled
            fmt = inst.get("timestamp_format")
            if fmt is not None and not isinstance(fmt, str):
                raise BadRequest(f"Instance {i}: `timestamp_format` must be a strftime format string")
            if "freq" in inst:
                f = inst["freq"]
                if f not in (0, 1, 2) or isinstance(f, bool):
                    raise BadRequest(f"Instance {i}: `freq` must be 0 (up to daily), 1 (weekly and monthly) or 2 "
                                     "(quarterly and yearly)")
            else:
                f = freq_of(ts) if ts else 0
            h = inst.get("horizon", max_horizon)
            if not isinstance(h, int) or isinstance(h, bool) or h < 1 or h > max_horizon:
                raise BadRequest(f"Instance {i}: `horizon` must be an integer from 1 to the maximum horizon {max_horizon}. "
                                 f"Got {h!r}. To increase the maximum horizon, recreate the endpoint with a higher "
                                 "`TIMESFM_HORIZON` env value.")
            c = inst.get("context") if dynamic else None
            if c is not None and (not isinstance(c, int) or isinstance(c, bool) or c < 1):
                raise BadRequest(f"Instance {i}: `context` must be a positive integer")
            for k in STATIC + DYNAMIC:
                given = inst.get(k)
                if given is None:
                    given = {}
                if not isinstance(given, dict):
                    raise BadRequest(f"Instance {i}: `{k}` must map covariate names to values")
                if i > 0 and set(given) != set(covariates[k]):
                    raise BadRequest(f"Instance {i}: All instances must have the same set of covariates if any.")
                for name, v in given.items():
                    if k in DYNAMIC and not isinstance(v, list):
                        raise BadRequest(f"Instance {i}: {k}[{name!r}] must be a list covering the input and the horizon")
                    if k in STATIC and isinstance(v, (list, dict)):
                        raise BadRequest(f"Instance {i}: {k}[{name!r}] must be one value")
                    covariates[k].setdefault(name, []).append(v)
            kw = inst.get("xreg_kwargs")
            if kw is not None:
                if not isinstance(kw, dict):
                    raise BadRequest(f"Instance {i}: `xreg_kwargs` must be an object")
                unknown = sorted(set(kw) - model.xreg_kwargs)
                if unknown:
                    raise BadRequest(f"Instance {i}: xreg_kwargs {', '.join(unknown)}: forecast_with_covariates takes "
                                     f"{', '.join(sorted(model.xreg_kwargs))}")
                if xreg_kwargs is not None and xreg_kwargs != kw:
                    raise BadRequest(f"Instance {i}: All instances must have the same xreg_kwargs if any.")
                xreg_kwargs = kw
            series.append(np.array(values, dtype=np.float64))
            freqs.append(f)
            horizons.append(h)
            contexts.append(c)
            stamps.append(ts)
            formats.append(fmt)
        with_covariates = any(covariates[k] for k in STATIC + DYNAMIC)
        results = [None] * len(series)
        if with_covariates:
            if dynamic:
                raise BadRequest("covariates are not taken by this deployment")
            if missing and any(covariates[k] for k in DYNAMIC):
                raise BadRequest("Dynamic covariates are not supported when input has missing timestamps.")
            try:
                with lock:
                    points = model.with_covariates(series, freqs, {k: v for k, v in covariates.items() if v},
                                                   xreg_kwargs or {})
            except ValueError as e:
                raise BadRequest(f"model.forecast_with_covariates failed from {e}.") from None
            results = [(np.asarray(p), None) for p in points]
        elif dynamic:
            # One compiled model a context and horizon, as each series
            # has its own context window.
            groups = {}
            for i, x in enumerate(series):
                groups.setdefault(plan(len(x), contexts[i], horizons[i]), []).append(i)
            with lock:
                for (c, h), idx in sorted(groups.items()):
                    points, quantiles = model.forecast([series[i] for i in idx], [freqs[i] for i in idx],
                                                       max(horizons[i] for i in idx), context=c, compiled_horizon=h)
                    for k, i in enumerate(idx):
                        results[i] = (points[k], quantiles[k])
        else:
            with lock:
                points, quantiles = model.forecast(series, freqs, max(horizons))
            results = [(points[i], quantiles[i]) for i in range(len(series))]
        out = []
        for i in range(len(series)):
            h = horizons[i]
            pts, qs = results[i]
            p = {"point_forecast": pts[:h].tolist()}
            if qs is not None:
                p["mean"] = qs[:h, 0].tolist()
                for j, name in enumerate(DECILES):
                    p[name] = qs[:h, j + 1].tolist()
            ts = stamps[i]
            if ts:
                step, last, fmt, future = ts[-1] - ts[-2], ts[-1], formats[i], []
                for _ in range(len(p["point_forecast"])):
                    last = last + step
                    try:
                        future.append(last.strftime(fmt) if fmt else last.isoformat())
                    except ValueError as e:
                        raise BadRequest(f"Instance {i}: timestamp_format {fmt!r}: {e}") from None
                p["timestamp"] = future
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
                if not isinstance(body, dict) or "instances" not in body:
                    raise BadRequest('Request must contain "instances" as a top-level key.')
                self.reply(200, {"predictions": forecast(body.get("instances"))})
            except (BadRequest, json.JSONDecodeError) as e:
                self.reply(400, {"error": str(e)})
            except Exception as e:  # the model's own failure
                self.reply(500, {"error": f"{type(e).__name__}: {e}"})

    print(f"cloudburrow: serving TimesFM on port {os.environ['AIP_HTTP_PORT']}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", int(os.environ["AIP_HTTP_PORT"])), Handler).serve_forever()


if __name__ == "__main__":
    main()
