package cli

import "testing"

func TestNormalizeLangDropsUndetermined(t *testing.T) {
	for in, want := range map[string]string{"und": "", "mul": "", "en-US": "en", "rus": "ru", "": ""} {
		if got := normalizeLang(in); got != want {
			t.Errorf("normalizeLang(%q) = %q, want %q", in, got, want)
		}
	}
}
