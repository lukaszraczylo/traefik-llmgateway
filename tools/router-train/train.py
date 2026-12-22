"""Fit the smart router v3 model and write smart_router_v3_model_gen.go.

Go extracts the features (TestRouterV3DumpFeatures),
so training and serving cannot drift apart.
Usage: python train.py [--repo ../..] [--report-only]
"""

import argparse
import base64
import glob
import json
import math
import os
import subprocess
import tempfile
import warnings

import numpy as np
from scipy.sparse import csr_matrix
from sklearn.linear_model import LogisticRegression
from sklearn.metrics import roc_auc_score
from sklearn.model_selection import StratifiedKFold

# scikit-learn 1.10 deprecates C; the pinned version reproduces the model.
warnings.filterwarnings("ignore", category=FutureWarning)

BUCKETS = 8192
INVERSE_REG = 0.1
FOLDS = 5
# The cost of an under-routed ask against an over-routed one, for thresholds.
UNDER_COST = 2.0
FIXTURE_DIRS = (
    "router_fixtures",
    "router_fixtures_dev",
    "router_fixtures_holdout2",
    "router_fixtures_holdout3",
)


def features(repo, rows):
    with tempfile.TemporaryDirectory() as tmp:
        src, dst = os.path.join(tmp, "in"), os.path.join(tmp, "out")
        with open(src, "w") as f:
            f.writelines(json.dumps(r) + "\n" for r in rows)
        env = dict(os.environ, ROUTER_V3_IN=src, ROUTER_V3_OUT=dst)
        subprocess.run(
            ["go", "test", "-count=1"] + ["-run", "TestRouterV3DumpFeatures", "."],
            cwd=repo,
            env=env,
            check=True,
        )
        with open(dst) as f:
            lists = [json.loads(line) for line in f]
        with open(dst + ".v2") as f:
            v2 = np.array([int(line) for line in f])
    data, indices, indptr = [], [], [0]
    for buckets in lists:
        indices += buckets
        data += [1 / math.sqrt(len(buckets))] * len(buckets)
        indptr.append(len(indices))
    return csr_matrix((data, indices, indptr), shape=(len(lists), BUCKETS)), v2


def domain_rows(repo):
    rows, lo, hi, source = [], [], [], []
    for d in FIXTURE_DIRS:
        pattern = os.path.join(repo, "testdata", d, "*.json")
        for path in sorted(glob.glob(pattern)):
            with open(path) as f:
                for fx in json.load(f):
                    rows.append({"request": fx["request"], "wire": fx["wire"]})
                    lo.append(fx["minTier"])
                    hi.append(fx["maxTier"])
                    source.append(d)
    here = os.path.dirname(os.path.abspath(__file__))
    for path in sorted(glob.glob(os.path.join(here, "data", "*.jsonl"))):
        with open(path) as f:
            for line in f:
                r = json.loads(line)
                rows.append({"text": r["text"]})
                lo.append(r["min"])
                hi.append(r["max"])
                source.append(os.path.basename(path)[: -len(".jsonl")])
    return rows, np.array(lo), np.array(hi), np.array(source)


def fit(domain, need):
    return LogisticRegression(C=INVERSE_REG, max_iter=500).fit(domain, need)


def held_out(domain, lo, splits):
    held = np.zeros((2, len(lo)))
    for train, test in splits:
        for head in (0, 1):
            m = fit(domain[train], (lo[train] > head).astype(int))
            held[head, test] = sigmoid(m.decision_function(domain[test]))
    return held.sum(axis=0)


def report(name, expected, lo, hi, first, top):
    rank = (expected >= first).astype(int) + (expected >= top)
    share = np.bincount(rank, minlength=3) / len(rank)
    print(
        f"{name}: n={len(lo)}"
        f" AUC mid {roc_auc_score(lo > 0, expected):.3f}"
        f" top {roc_auc_score(lo > 1, expected):.3f}"
        f" under {(rank < lo).mean():.3f} over {(rank > hi).mean():.3f}"
        f" shares {share[0]:.2f}/{share[1]:.2f}/{share[2]:.2f}"
    )


def equal_shares(name, expected, v2, lo, hi):
    """Compare both classifiers when v3 gets exactly the tier counts of v2."""
    order = np.argsort(np.argsort(expected, kind="stable"))
    rank = np.ones(len(lo), int)
    rank[order < (v2 == 0).sum()] = 0
    rank[order >= len(lo) - (v2 == 2).sum()] = 2
    share = np.bincount(v2, minlength=3) / len(v2)
    print(
        f"{name}: n={len(lo)}"
        f" shares {share[0]:.2f}/{share[1]:.2f}/{share[2]:.2f}"
        f" v2 under {(v2 < lo).mean():.3f} over {(v2 > hi).mean():.3f}"
        f" v3 under {(rank < lo).mean():.3f} over {(rank > hi).mean():.3f}"
    )


def quantise(model):
    w = model.coef_[0]
    scale = np.abs(w).max() / 127
    return np.round(w / scale).astype(np.int8), scale, model.intercept_[0]


def sigmoid(z):
    return 1 / (1 + np.exp(-z))


def pick_thresholds(expected, lo, hi):
    best = None
    grid = np.arange(0.1, 1.8, 0.02)
    for first in grid:
        for top in grid[grid > first + 0.1]:
            rank = (expected >= first).astype(int) + (expected >= top)
            cost = (
                UNDER_COST * np.maximum(lo - rank, 0).sum()
                + np.maximum(rank - hi, 0).sum()
            )
            if best is None or cost < best[0]:
                best = (cost, first, top)
    return best[1], best[2]


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    ap = argparse.ArgumentParser()
    ap.add_argument(
        "--repo",
        default=os.path.join(here, "..", ".."),
    )
    ap.add_argument("--report-only", action="store_true")
    args = ap.parse_args()

    rows, lo, hi, source = domain_rows(args.repo)
    domain, v2 = features(args.repo, rows)

    folds = StratifiedKFold(FOLDS, shuffle=True, random_state=0).split(
        np.zeros(len(lo)), lo
    )
    expected = held_out(domain, lo, folds)
    first, top = pick_thresholds(expected, lo, hi)
    print(f"thresholds {first:.2f} {top:.2f}")
    report("random folds", expected, lo, hi, first, top)
    others = held_out(
        domain,
        lo,
        [
            (np.where(source != s)[0], np.where(source == s)[0])
            for s in np.unique(source)
        ],
    )
    report("source held out", others, lo, hi, first, top)
    for s in np.unique(source):
        i = source == s
        report(f"  held out {s}", others[i], lo[i], hi[i], first, top)
    unseen = np.isin(source, ["agentic", "multilingual"])
    for name, i in (
        ("all", np.ones(len(lo), bool)),
        ("asks v2 was not tuned on", unseen),
    ):
        equal_shares(f"{name}, random folds", expected[i], v2[i], lo[i], hi[i])
        held = others[i]
        equal_shares(f"{name}, source held out", held, v2[i], lo[i], hi[i])
    if args.report_only:
        return

    out = [
        "// Code generated by tools/router-train/train.py; DO NOT EDIT.",
        "",
        "package traefikllmgateway",
        "",
        "const (",
    ]
    out.append(f"\tsmartV3FirstAt = {round(first * 1000)}")
    out.append(f"\tsmartV3TopAt = {round(top * 1000)}")
    for name, head in (("Mid", 0), ("Top", 1)):
        model = fit(domain, (lo > head).astype(int))
        w, scale, bias = quantise(model)
        out.append(f"\tsmartV3{name}Scale = {scale:.8f}")
        out.append(f"\tsmartV3{name}Bias = {bias:.8f}")
        encoded = base64.b64encode(w.tobytes()).decode()
        out.append(
            f'\tsmartV3{name}Weights = "{encoded}" // #nosec G101 -- model weights'
        )
    out += [")", ""]
    path = os.path.join(args.repo, "smart_router_v3_model_gen.go")
    with open(path, "w") as f:
        f.write("\n".join(out))
    subprocess.run(["gofmt", "-w", path], check=True)


if __name__ == "__main__":
    main()
