package pipeline

import (
	"math"
	"slices"
	"testing"
)

var testConfig = PolicyConfig{KeepThreshold: 0.5, RandomFloor: 0.02}

// fixed returns a random source that yields the given values in order and
// fails the test if it is asked for more.
func fixed(t *testing.T, values ...float64) (rnd func() float64, draws *int) {
	t.Helper()
	n := 0
	return func() float64 {
		if n >= len(values) {
			t.Fatalf("random source drawn %d times, only %d values provided", n+1, len(values))
		}
		v := values[n]
		n++
		return v
	}, &n
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name      string
		pKeep     Probability
		draw      []float64 // values the random source will return
		wantKeep  bool
		wantWhy   Rule
		wantDraws int
	}{
		{"kev keep", 0.93, nil, true, RuleAboveThreshold, 0},
		{"kev keep, well above", 0.8, nil, true, RuleAboveThreshold, 0},
		{"kev keep, just above", 0.65, nil, true, RuleAboveThreshold, 0},
		{"kev keep at threshold", 0.5, nil, true, RuleAboveThreshold, 0},
		{"random-floor keep", 0.1, []float64{0.01}, true, RuleRandomFloor, 1},
		{"drop just below threshold", 0.4999, []float64{0.5}, false, RuleBelowThreshold, 1},
		{"drop at floor boundary", 0.1, []float64{0.02}, false, RuleBelowThreshold, 1},
		{"drop", 0.1, []float64{0.9}, false, RuleBelowThreshold, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rnd, draws := fixed(t, tt.draw...)
			d := NewPolicy(testConfig, rnd).Decide(tt.pKeep)
			if d.Keep != tt.wantKeep || d.Rule != tt.wantWhy {
				t.Errorf("decision = keep:%v rule:%s, want keep:%v rule:%s", d.Keep, d.Rule, tt.wantKeep, tt.wantWhy)
			}
			if !d.Scored || d.PKeep != tt.pKeep {
				t.Errorf("probabilities not recorded: %+v", d)
			}
			if *draws != tt.wantDraws {
				t.Errorf("random draws = %d, want %d", *draws, tt.wantDraws)
			}
		})
	}
}

func TestFallback(t *testing.T) {
	rnd, _ := fixed(t, 0.01, 0.5)
	p := NewPolicy(testConfig, rnd)

	keep := p.Fallback()
	if !keep.Keep || keep.Rule != RuleFallback || keep.Scored {
		t.Errorf("fallback keep = %+v", keep)
	}
	drop := p.Fallback()
	if drop.Keep || drop.Rule != RuleFallback || drop.Scored {
		t.Errorf("fallback drop = %+v", drop)
	}
}

func TestRandomFloorExtremes(t *testing.T) {
	never := NewPolicy(PolicyConfig{KeepThreshold: 0.5, RandomFloor: 0}, func() float64 { return 0 })
	if d := never.Decide(0.1); d.Keep {
		t.Errorf("random_floor 0 kept a trace: %+v", d)
	}
	if d := never.Fallback(); d.Keep {
		t.Errorf("random_floor 0 kept a fallback trace: %+v", d)
	}

	always := NewPolicy(PolicyConfig{KeepThreshold: 0.5, RandomFloor: 1}, func() float64 { return 0.999999 })
	if d := always.Decide(0.1); !d.Keep || d.Rule != RuleRandomFloor {
		t.Errorf("random_floor 1 dropped a trace: %+v", d)
	}
}

func TestDefaultRandomSourceRate(t *testing.T) {
	p := NewPolicy(PolicyConfig{KeepThreshold: 0.5, RandomFloor: 0.2}, nil)
	kept := 0
	const n = 20000
	for i := 0; i < n; i++ {
		if p.Decide(0.1).Keep {
			kept++
		}
	}
	if rate := float64(kept) / n; rate < 0.17 || rate > 0.23 {
		t.Errorf("random-floor keep rate = %.3f, want about 0.20", rate)
	}
}

// Any check reaching its own threshold keeps the trace and flags it; its
// severity is the checks' average answer, flagged or not.
func TestDecideChecks(t *testing.T) {
	checks := []Check{
		{Question: "answer_wrong"},
		{Question: "unsupported", Threshold: 0.8},
		{Question: "missing_tools"},
	}
	tests := []struct {
		name         string
		answers      map[string]Probability
		draw         []float64
		wantRule     Rule
		wantFlags    []string
		wantSeverity float64
	}{
		{"one low-priority check", map[string]Probability{"answer_wrong": 0.2, "unsupported": 0.1, "missing_tools": 0.9},
			nil, RuleAboveThreshold, []string{"missing_tools"}, 0.4},
		{"flags in priority order", map[string]Probability{"answer_wrong": 0.5, "unsupported": 0.9, "missing_tools": 1},
			nil, RuleAboveThreshold, []string{"answer_wrong", "unsupported", "missing_tools"}, 0.8},
		{"below its own threshold", map[string]Probability{"answer_wrong": 0.2, "unsupported": 0.7, "missing_tools": 0.1},
			[]float64{0.9}, RuleBelowThreshold, []string{}, 1.0 / 3},
		// missing_tools failed: the average is over the two that answered.
		{"random floor keeps with no flags", map[string]Probability{"answer_wrong": 0.2, "unsupported": 0.1},
			[]float64{0.01}, RuleRandomFloor, []string{}, 0.15},
	}
	for _, tt := range tests {
		rnd, _ := fixed(t, tt.draw...)
		d, flags := NewPolicy(testConfig, rnd).DecideChecks(0.9, checks, tt.answers)
		if d.Rule != tt.wantRule || !slices.Equal(flags, tt.wantFlags) || math.Abs(d.Severity-tt.wantSeverity) > 1e-9 {
			t.Errorf("%s: rule %s, flags %q, severity %v; want %s, %q, %v", tt.name, d.Rule, flags, d.Severity, tt.wantRule, tt.wantFlags, tt.wantSeverity)
		}
		if !d.Scored || d.PKeep != 0.9 {
			t.Errorf("%s: p_keep not recorded: %+v", tt.name, d)
		}
	}

	// With no checks, p_keep alone decides.
	if d, flags := NewPolicy(testConfig, nil).DecideChecks(0.6, nil, nil); !d.Keep || d.Rule != RuleAboveThreshold || flags != nil || d.Severity != 0.6 {
		t.Errorf("no checks: %+v, flags %q", d, flags)
	}
}

// A kept trace alerts only on strong evidence: several answers sure at once,
// severity when that criterion is on, or a keep rule. Samples and fallbacks
// never alert.
func TestAlert(t *testing.T) {
	cfg := testConfig
	cfg.Alert = AlertConfig{Agree: 2, AgreeThreshold: 0.8, KeepRules: true}
	withSeverity := cfg
	withSeverity.Alert.Severity = 0.7
	sure := map[string]Probability{"answer_wrong": 0.9, "unsupported": 0.8, "missing_tools": 0.1}
	one := map[string]Probability{"answer_wrong": 0.95, "unsupported": 0.79}
	kept := Decision{Keep: true, Scored: true, Rule: RuleAboveThreshold, Severity: 0.75}
	tests := []struct {
		name    string
		cfg     PolicyConfig
		d       Decision
		answers map[string]Probability
		want    AlertBy
	}{
		{"two answers agree", cfg, kept, sure, AlertByAgreement},
		{"one sure answer is not enough", cfg, kept, one, ""},
		{"severity criterion", withSeverity, kept, one, AlertBySeverity},
		{"severity below its bar", withSeverity, Decision{Keep: true, Scored: true, Rule: RuleAboveThreshold, Severity: 0.6}, one, ""},
		{"dropped never alerts", cfg, Decision{Scored: true, Rule: RuleBelowThreshold}, sure, ""},
		{"random-floor sample never alerts", cfg, Decision{Keep: true, Scored: true, Rule: RuleRandomFloor}, sure, ""},
		{"fallback never alerts", cfg, Decision{Keep: true, Rule: RuleFallback}, nil, ""},
		{"keep rule", cfg, Decision{Keep: true, Rule: RuleKeepRule, Severity: 1}, nil, AlertByKeepRule},
		{"keep rules off", testConfig, Decision{Keep: true, Rule: RuleKeepRule, Severity: 1}, nil, ""},
		{"all off", testConfig, kept, sure, ""},
	}
	for _, tt := range tests {
		alert, by := NewPolicy(tt.cfg, nil).Alert(tt.d, tt.answers)
		if alert != (tt.want != "") || by != tt.want {
			t.Errorf("%s: alert %t by %q, want %q", tt.name, alert, by, tt.want)
		}
	}
}
