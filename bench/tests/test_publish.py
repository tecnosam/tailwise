import json
from pathlib import Path

from tailwise_bench import publish


def summary(variant: str) -> dict:
    review = {"review": {"at_rate": {"0.1": {"precision": 0.4, "ci95": [0.2, 0.6], "reviewed": 40,
                                             "vs_baseline": {"gain": 0.1, "ci95": [-0.1, 0.3], "not_better": 0.2}}}},
              "roc_auc": 0.7}
    group = {"runs_scored": 100, "failed": 40, "tokens": 300_000, "cost_per_run_usd": 0.0002, "default": review}
    meta = {"run_id": "20261105T121615Z_abc", "variant": variant, "jev_models": ["jev-1"],
            "source": {"base_sha": "abc"}, "config": {"review_budget": 0.05,
                                                      "cost": {"usd_per_million_input_tokens": 0.042}}}
    return {"meta": meta, "datasets": {"tau": group}, "detectable": {"tau": group}}


def test_publish(tmp_path: Path) -> None:
    run = tmp_path / "run"
    run.mkdir()
    (run / "summary.json").write_text(json.dumps(summary("tau-actions+rules")))
    data = publish.write([run], tmp_path / "out" / "benchmark.json")
    assert data["date"] == "2026-11-05"
    assert data["scenario"]["reviews"] == 500 and data["scenario"]["random_found"] == 50
    assert [(r["slice"], r["setup"], r["rules"]) for r in data["results"]] == [
        ("all", "tau-actions", True), ("detectable", "tau-actions", True)]
    r = data["results"][0]
    assert r["found"] == 200 and r["found_ci95"] == [100, 300] and r["multiple"] == 4
    assert r["reviews_per_failure"] == 2.5 and r["random_reviews_for_same"] == 2000
    assert abs(r["jev_usd"] - 2) < 1e-9 and abs(r["jev_usd_per_extra_failure"] - 2 / 150) < 1e-9
    assert r["vs_baseline"]["against"] == "jev_alone" and not r["rough"]
    assert r["alerting"] is None and data["schema"] == 2  # analysed before alerting was measured


def test_publish_alerting(tmp_path: Path) -> None:
    s = summary("builtin")
    point = {"precision": 0.2, "precision_ci95": [0.1, 0.3], "recall": 0.5, "alerts_per_1k": 125,
             "real_per_1k": 25, "noise_per_1k": 100, "noise_per_real": 4.0}
    s["datasets"]["tau"]["default"]["at_threshold"] = {"resampled": {"0.05": point}}
    s["datasets"]["tau"]["default"]["alerts"] = {"recall_at_precision": {"0.05": {"0.8": {
        "reachable": 0.4, "when_reached": {"recall": 0.1, "alerts_per_1k": 6.0}}}}}
    run = tmp_path / "run"
    run.mkdir()
    (run / "summary.json").write_text(json.dumps(s))
    a = publish.build([run])["results"][0]["alerting"]
    assert a["failure_rate"] == 0.05 and a["real_per_1k"] == 25 and a["noise_per_real"] == 4.0
    assert a["at_precision_80"] == {"reachable": 0.4, "recall": 0.1, "alerts_per_1k": 6.0}
