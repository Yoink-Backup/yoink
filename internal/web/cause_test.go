package web

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/failure"
)

// A failure reads as a sentence: the catalog's, the platform's message, or a known reason's words; a reason code the
// platform recorded alone stays beside its words, never hidden.
func TestAFailureReadsAsASentenceWithItsCode(t *testing.T) {
	oom, _ := failure.Explain(failure.OutOfMemory)
	for _, c := range []struct {
		explanation     *failure.Explanation
		message, reason string
		want            cause
	}{
		{&oom, "OutOfMemory", "OutOfMemory", cause{Words: oom.Summary}},
		{nil, "checksum differs", "VerifyFailed", cause{Words: "checksum differs"}},
		{nil, "VerifyFailed", "VerifyFailed", cause{"The checks of the restored data failed.", "VerifyFailed"}},
		{nil, "", "VerifyFailed", cause{"The checks of the restored data failed.", "VerifyFailed"}},
		{nil, "SomethingNew", "SomethingNew", cause{"The platform recorded only its reason code.", "SomethingNew"}},
		{nil, "", "", cause{Words: "The platform recorded no message for this failure."}},
	} {
		if got := causeOf(c.explanation, c.message, c.reason); got != c.want {
			t.Errorf("%q/%q: got %+v, want %+v", c.message, c.reason, got, c.want)
		}
	}
	if got := (cause{"The checks of the restored data failed.", "VerifyFailed"}).Sentence(); got != "The checks of the restored data failed. (VerifyFailed)" {
		t.Errorf("the sentence is %q", got)
	}
}
