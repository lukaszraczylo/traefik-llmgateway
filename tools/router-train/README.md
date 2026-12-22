# Router v3 training

`train.py` fits the model of `classifier: v3` and writes `smart_router_v3_model_gen.go`. CI does not run it.

## Data

A language model wrote all the asks and labels. No user traffic and no public prompt is in the data. Each ask has the lowest tier that answers it reliably and the highest tier that is not a waste.

| Source | Asks | Origin | Licence |
| --- | --- | --- | --- |
| `data/agentic.jsonl` | 320 | written by a language model for this repository | as the repository |
| `data/multilingual.jsonl` | 320 | written by a language model for this repository | as the repository |
| `testdata/router_fixtures` | 161 | written by a language model for this repository | as the repository |
| `testdata/router_fixtures_dev` | 109 | written by a language model for this repository | as the repository |
| `testdata/router_fixtures_holdout2` | 120 | written by a language model for this repository | as the repository |
| `testdata/router_fixtures_holdout3` | 150 | written by a language model for this repository | as the repository |

The names, addresses and hosts in these files are made up.

`testdata/router_fixtures_holdout4` (240 asks, same origin) is not training data. It is a seen set: its results were read during development, so it does not prove that a change is good. Do not train or tune on it. An independent claim needs a new set.

## Run

1. Install the packages: `pip install -r requirements.txt`. The versions are pinned, so the model file comes out byte for byte the same.
2. Run `python train.py`. Add `--report-only` to keep the model file.
3. Run `go test -run Router ./...` in the repository root.

`train.py` calls `TestRouterV3DumpFeatures`, so Go extracts the features for training and for serving. If you change `v3Features` or a marker list that it reads, train the model again.

## Results

The thresholds (0.62 and 0.82) come from the random-fold predictions, so those numbers are optimistic. Under-routing is a rank below the lowest good tier. Over-routing is a rank above the highest good tier.

| Predictions on 1180 asks | AUC above cheap | AUC top | Under | Over |
| --- | --- | --- | --- | --- |
| random folds | 0.857 | 0.785 | 5.8% | 19.6% |
| one source held out | 0.690 | 0.575 | 18.3% | 14.7% |

When the agentic source is held out, the top AUC is 0.512. That is chance. The model does not transfer to a kind of ask that it did not see.

The next table gives v3 the same number of asks in each tier as v2 (layout 0/150/350).

| Set | Folds | v2 under / over | v3 under / over |
| --- | --- | --- | --- |
| all 1180 (v2 was tuned on 540 of them) | random | 17.7% / 13.3% | 12.8% / 10.2% |
| all 1180 | source held out | 17.7% / 13.3% | 20.4% / 13.2% |
| 640 asks that v2 was not tuned on | random | 32.7% / 15.3% | 24.4% / 6.6% |
| 640 asks that v2 was not tuned on | source held out | 32.7% / 15.3% | 29.7% / 8.6% |
| holdout4, 240, seen | final model | 32.1% / 11.7% | 27.1% / 7.5% |

With a source held out, v3 is worse than v2 on the full set and only a little better on the 640 asks. Thus `classifier: v3` stays opt-in.
