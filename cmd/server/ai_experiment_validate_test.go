package main

import (
	"strings"
	"testing"
)

// r1-4: experiment definitions inject a model override and a system-prompt suffix
// into every user's assist calls, so they are validated and size-capped.
func TestValidateAIExperiment(t *testing.T) {
	ok := aiExperiment{ID: "exp-assist-v1", Variants: map[string]int{"control": 50, "treatment": 50},
		VariantModels:       map[string]string{"treatment": " qwen-max "},
		VariantPromptSuffix: map[string]string{"treatment": "  回答更简洁。 "}}
	if err := validateAIExperiment(&ok); err != nil {
		t.Fatalf("valid experiment rejected: %v", err)
	}
	if ok.Name != "exp-assist-v1" || ok.VariantModels["treatment"] != "qwen-max" || ok.VariantPromptSuffix["treatment"] != "回答更简洁。" {
		t.Fatalf("not normalized: %+v", ok)
	}
	def := aiExperiment{ID: "e1"}
	if err := validateAIExperiment(&def); err != nil || def.Variants["control"] != 100 {
		t.Fatalf("default variants: %+v err=%v", def, err)
	}

	bad := map[string]aiExperiment{
		"empty id":         {ID: "  "},
		"bad id":           {ID: "../x"},
		"sum not 100":      {ID: "e", Variants: map[string]int{"a": 50, "b": 40}},
		"negative pct":     {ID: "e", Variants: map[string]int{"a": 150, "b": -50}},
		"bad variant name": {ID: "e", Variants: map[string]int{"a b": 100}},
		"unknown model variant": {ID: "e", Variants: map[string]int{"a": 100},
			VariantModels: map[string]string{"zzz": "m"}},
		"model with newline": {ID: "e", Variants: map[string]int{"a": 100},
			VariantModels: map[string]string{"a": "m\nx"}},
		"oversized suffix": {ID: "e", Variants: map[string]int{"a": 100},
			VariantPromptSuffix: map[string]string{"a": strings.Repeat("x", aiExperimentMaxSuffix+1)}},
	}
	for name, exp := range bad {
		e := exp
		if err := validateAIExperiment(&e); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}
}
