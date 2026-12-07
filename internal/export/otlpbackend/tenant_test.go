package otlpbackend

import (
	"context"
	"testing"

	"github.com/tecnosam/tailwise/internal/pipeline"
)

// The root span says which config version decided the trace, when the
// engine knows it.
func TestRootSpanCarriesConfigVersion(t *testing.T) {
	for _, version := range []int64{0, 3} {
		up := &fakeUploader{}
		if err := New(up, nil).Send(context.Background(), pipeline.Record{Trace: sampleTrace(), Decision: keepHigh, ConfigVersion: version}); err != nil {
			t.Fatal(err)
		}
		a := attrsOf(spansOf(up.uploads[0])[0].Attributes)
		got, ok := a["eval.config_version"]
		switch {
		case version == 0 && ok:
			t.Errorf("eval.config_version %v present without a version", got)
		case version > 0 && got.GetIntValue() != version:
			t.Errorf("eval.config_version = %v, want %d", got, version)
		}
	}
}
