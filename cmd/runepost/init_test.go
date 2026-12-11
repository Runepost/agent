package main

import (
	"strings"
	"testing"

	"github.com/runepost/agent/internal/flow"
)

// The files `init` writes must pass validation as they are, for both sources.
func TestSampleFlowsValidate(t *testing.T) {
	for _, src := range []string{"clickup", "github"} {
		var flows []*flow.Flow
		for _, text := range []string{sampleFeature, sampleResearch} {
			f, err := flow.Parse([]byte(strings.ReplaceAll(text, "clickup:", src+":")))
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			flows = append(flows, f)
		}
		if errs := flow.Validate(flows, src, false); len(errs) > 0 {
			t.Fatalf("%s: %v", src, errs)
		}
	}
}
