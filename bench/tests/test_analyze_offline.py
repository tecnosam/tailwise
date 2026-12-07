"""bench analyze: rows read back from runs.csv, the recorded config, and the
false-positive audit."""

from pathlib import Path

import pytest

from tailwise_bench import analyze, report
from dataclasses import replace

from tailwise_bench.config import Config, from_dict


def row(i: int, failed: int, severity: float, ds: str = "tau") -> dict:
    return {"dataset": ds, "subset": "s", "run_id": str(i), "trace_id": f"t{i}", "task": f"{ds}:{i // 2}",
            "failed": failed, "p_keep": severity, "kept": int(severity >= 0.5), "answer_wrong": severity,
            "flags": "answer_wrong" if severity >= 0.5 else "", "severity": severity, "cause": "", "tokens": 10,
            "error": "", "meta_trace_detectable": 1, "meta_reward": 1.0 - failed,
            "severity_jev": severity, "kept_jev": int(severity >= 0.5)}


def test_read_rows_round_trips_runs_csv(tmp_path: Path) -> None:
    rows = [row(0, 1, 0.9), {**row(1, 0, 0.2), "p_keep": None, "kept": None, "severity": None,
                             "severity_jev": None, "kept_jev": None}]
    report.write_csv(tmp_path / "runs.csv", rows)
    back = analyze.read_rows(tmp_path / "runs.csv")
    assert back == rows
    assert back[0]["run_id"] == "0" and back[0]["flags"] == "answer_wrong" and back[1]["flags"] == ""


def test_from_dict_keeps_recorded_settings_and_fills_new_ones() -> None:
    base = Config(path=Path("config.yaml"), precision_floors=(0.6,))
    cfg = from_dict({"seed": 3, "review_budget": 0.1, "budgets": [0.1], "tailwise": {"keep_threshold": 0.7},
                     "score_hash": "x", "path": "/elsewhere"}, base)
    assert cfg.seed == 3 and cfg.review_budget == 0.1 and cfg.budgets == (0.1,)
    assert cfg.tailwise.keep_threshold == 0.7 and cfg.precision_floors == (0.6,) and cfg.path == base.path


def test_audit_adjusts_precision_by_the_sampled_share(tmp_path: Path) -> None:
    # 10 runs kept: 6 failed, 4 successful; 2 of the 4 audited, 1 a missed error.
    rows = [row(i, 1, 0.9) for i in range(6)] + [row(i, 0, 0.8) for i in range(6, 10)] + \
           [row(i, 0, 0.1) for i in range(10, 40)]
    labels = {("tau", "6"): "missed_error", ("tau", "7"): "noise"}
    a = analyze.audit(rows, labels, budget=0.25, seed=0)["kept"]
    assert (a["alerts"], a["false_positives"], a["audited"], a["missed_error"], a["noise"]) == (10, 4, 2, 1, 1)
    assert a["precision"] == pytest.approx(0.6) and a["precision_adjusted"] == pytest.approx((6 + 0.5 * 4) / 10)


def test_audit_sample_and_labels_file(tmp_path: Path) -> None:
    rows = [row(i, 1, 0.9) for i in range(6)] + [row(i, 0, 0.8) for i in range(6, 10)] + \
           [row(i, 0, 0.1) for i in range(10, 40)]
    first = analyze.audit_sample(rows, 0.25, per_dataset=3, seed=0, have=set())
    assert len(first) == 3 and all(r["category"] == "" for r in first)
    assert {r["run_id"] for r in first} <= {"6", "7", "8", "9"}
    have = {(r["dataset"], r["run_id"]) for r in first}
    assert len(analyze.audit_sample(rows, 0.25, per_dataset=4, seed=0, have=have)) == 1
    path = tmp_path / "labels.csv"
    report.write_csv(path, [{**first[0], "category": "noise"}, first[1]])
    assert analyze.read_labels(path) == {("tau", first[0]["run_id"]): "noise"}
    report.write_csv(path, [{**first[0], "category": "bogus"}])
    with pytest.raises(ValueError):
        analyze.read_labels(path)


def test_read_rows_fills_columns_older_folders_lack(tmp_path: Path) -> None:
    old = {k: v for k, v in row(0, 1, 0.9).items() if k not in ("task", "severity_jev", "kept_jev")}
    report.write_csv(tmp_path / "runs.csv", [{**old, "meta_instance_id": "repo-1"}])
    back = analyze.read_rows(tmp_path / "runs.csv")[0]
    assert back["task"] == "tau:repo-1" and back["severity_jev"] == 0.9 and back["kept_jev"] == 1


def test_alert_matches_the_policy() -> None:
    cfg = Config(path=Path("config.yaml"))  # agree 2 at 0.8, severity off, keep rules on
    kept = {"kept": 1, "severity": 0.9}
    assert analyze.alert(kept, {"answer_wrong": 0.9, "unsupported_answer": 0.8}, cfg) == (1, "agreement")
    assert analyze.alert(kept, {"answer_wrong": 0.99, "unsupported_answer": 0.79, "x": None}, cfg) == (0, "")
    assert analyze.alert({**kept, "kept": 0}, {"a": 0.9, "b": 0.9}, cfg) == (0, "")
    assert analyze.alert({"kept": 1, "rule_keep": 1, "severity": 1.0}, {}, cfg) == (1, "keep_rule")
    sev = replace(cfg, tailwise=replace(cfg.tailwise, alert_severity=0.85, alert_keep_rules=False))
    assert analyze.alert(kept, {"answer_wrong": 0.9}, sev) == (1, "severity")
    assert analyze.alert({"kept": 1, "rule_keep": 1, "severity": 1.0}, {}, sev) == (0, "")


def test_with_alerts_reads_the_answer_columns() -> None:
    cfg = Config(path=Path("config.yaml"))
    r = {**row(0, 1, 0.9), "answer_answer_wrong": 0.9, "answer_unsupported_answer": 0.85, "answer_other": 0.1}
    low = {**row(1, 0, 0.9), "answer_answer_wrong": 0.9, "answer_unsupported_answer": 0.5}
    out = analyze.with_alerts([r, low], cfg)
    assert (out[0]["alert"], out[0]["alert_by"]) == (1, "agreement") and out[1]["alert"] == 0
