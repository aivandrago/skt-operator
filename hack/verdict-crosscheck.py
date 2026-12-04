#!/usr/bin/env python3
"""Independent analysis for the M3 exit check "verdicts match a manual analysis".

Generates the verdict fixtures in internal/verdict/testdata/ (seeded, reproducible) and judges every one
with classical statistics, independent of the Go code:

  latency  Wilcoxon signed-rank test on log(canary/control) per window, two-sided, alpha 0.05;
           Hodges-Lehmann estimate for the direction
  errors   one-sided Wilcoxon on (canary - control - maxIncrease) > 0, alpha 0.025
  rule     measurement.md §1: regressed if errors or latency are significantly worse; improved if latency
           is significantly better AND the symptom fell; neutral otherwise; inconclusive with < 10 windows
           or too few requests.

The Go test (internal/verdict/verdict_test.go) runs the controller's bootstrap verdict on the same files and
fails if any verdict differs from "manual" here.

Usage: python3 hack/verdict-crosscheck.py   (needs numpy and scipy)
"""
import json
import os

import numpy as np
from scipy import stats

OUT = os.path.join(os.path.dirname(__file__), "..", "internal", "verdict", "testdata")
MAX_ERR = 0.005  # 0.5 pp


def series(rng, n, base, noise, swing=0.0):
    """Per-window p99 in seconds: a shared traffic swing (same for canary and control) times noise."""
    t = np.arange(n)
    shared = base * (1 + swing * np.sin(2 * np.pi * t / max(n, 1)))
    return shared, lambda effect: shared * (1 + effect) * rng.lognormal(0, noise, n)


def case(name, seed, n=60, effect=0.0, noise=0.05, swing=0.0, err_c=0.002, err_k=0.002, err_noise=0.0005,
         before=120.0, after=0.0, enough=True, outliers=0):
    rng = np.random.default_rng(seed)
    _, make = series(rng, n, 0.050, noise, swing)
    control = make(0.0)
    canary = make(effect)
    for i in rng.choice(n, size=outliers, replace=False) if outliers else []:
        canary[i] *= 4  # GC pause, a noisy neighbour
    ec = np.clip(rng.normal(err_c, err_noise, n), 0, 1)
    ek = np.clip(rng.normal(err_k, err_noise, n), 0, 1)
    return {"name": name, "canaryLatency": canary.round(6).tolist(), "controlLatency": control.round(6).tolist(),
            "canaryErrors": ec.round(6).tolist(), "controlErrors": ek.round(6).tolist(),
            "symptomBefore": before, "symptomAfter": after, "enoughRequests": enough, "maxErrorIncrease": MAX_ERR}


def manual(f):
    c, k = np.array(f["canaryLatency"]), np.array(f["controlLatency"])
    if len(c) < 10 or not f["enoughRequests"]:
        return "inconclusive", {}
    d = np.log(c / k)
    p_lat = stats.wilcoxon(d).pvalue
    walsh = (d[:, None] + d[None, :])[np.triu_indices(len(d))] / 2
    hl = float(np.median(walsh))
    ec, ek = np.array(f["canaryErrors"]), np.array(f["controlErrors"])
    p_err = stats.wilcoxon(ec - ek - f["maxErrorIncrease"], alternative="greater").pvalue
    info = {"latencyP": round(float(p_lat), 6), "latencyHL": round(float(np.expm1(hl)), 4),
            "errorsP": round(float(p_err), 6)}
    if p_err < 0.025:
        return "regressed", info
    if p_lat < 0.05 and hl > 0:
        return "regressed", info
    fell = f["symptomBefore"] < 0 or f["symptomAfter"] < f["symptomBefore"]
    if p_lat < 0.05 and hl < 0 and fell:
        return "improved", info
    return "neutral", info


CASES = [
    case("clear-improvement", 1, effect=-0.15),
    case("clear-regression", 2, effect=+0.15),
    case("no-effect", 3, effect=0.0),
    case("small-effect-in-noise", 4, effect=-0.01, noise=0.15),
    case("improvement-under-traffic-swing", 5, effect=-0.08, swing=0.6),
    case("regression-under-traffic-swing", 6, effect=+0.08, swing=0.6),
    case("improvement-with-outliers", 7, effect=-0.12, outliers=4),
    case("latency-better-errors-worse", 8, effect=-0.10, err_c=0.015),
    case("latency-better-symptom-rises", 9, effect=-0.10, before=120, after=125),
    case("too-few-windows", 10, n=6, effect=-0.30),
    case("not-enough-requests", 11, effect=-0.20, enough=False),
    case("small-real-improvement-long-run", 12, n=240, effect=-0.03, noise=0.08),
    case("errors-up-within-limit", 13, effect=-0.10, err_c=0.004),
]

if __name__ == "__main__":
    os.makedirs(OUT, exist_ok=True)
    width = max(len(c["name"]) for c in CASES)
    for f in CASES:
        f["manual"], f["manualStats"] = manual(f)
        with open(os.path.join(OUT, f["name"] + ".json"), "w") as fh:
            json.dump(f, fh, indent=1)
        print(f"{f['name']:<{width}}  {f['manual']:<12} {f['manualStats']}")
