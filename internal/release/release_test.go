package release

import (
	"strings"
	"testing"
)

func TestFormatAdviceWarnsOnlyForANewerFormat(t *testing.T) {
	if got := FormatAdvice(BackupFormat + 1); !strings.Contains(got, "update yoink") {
		t.Errorf("a newer format is warned about: %q", got)
	}
	for _, found := range []int{0, BackupFormat} {
		if got := FormatAdvice(found); got != "" {
			t.Errorf("format %d needs no warning, got %q", found, got)
		}
	}
}
