package web

import (
	"strings"

	"github.com/Yoink-Backup/yoink/internal/failure"
)

// reasonWords are the plain words of the reasons a run can end with that are no class of the failure catalog: the
// reasons of Kubernetes' Jobs and containers, and older reasons of the platform's. A reason that is a class has its
// catalog's wording instead.
var reasonWords = map[string]string{
	"VerifyFailed":         "The checks of the restored data failed.",
	"BackoffLimitExceeded": "Its Job failed as many times as it may be retried.",
	"DeadlineExceeded":     "Its Job ran longer than it may.",
	"OOMKilled":            "A container ran out of memory.",
	"Evicted":              "The node evicted its Pod.",
	"ImagePullBackOff":     "The cluster could not pull a container's image.",
	"ErrImagePull":         "The cluster could not pull a container's image.",
	"StartError":           "A container could not start.",
	"Error":                "A container exited with an error.",
}

// cause is why a run failed, in words people read: Words, and Code, the raw reason the words stand for, which the page
// shows beside them so that it is never hidden.
type cause struct{ Words, Code string }

// causeOf says why a run failed: its catalog class's summary; the platform's own message; or, when the platform
// recorded only a reason code, that code with its words where they are known.
func causeOf(e *failure.Explanation, message, reason string) cause {
	switch {
	case e != nil:
		return cause{Words: e.Summary}
	case message != "" && message != reason:
		return cause{Words: message}
	case reason != "":
		if words, ok := reasonWords[reason]; ok {
			return cause{Words: words, Code: reason}
		}
		return cause{Words: "The platform recorded only its reason code.", Code: reason}
	}
	return cause{Words: "The platform recorded no message for this failure."}
}

// Sentence is the cause as one line of text, its code in brackets.
func (c cause) Sentence() string {
	if c.Code == "" {
		return c.Words
	}
	return c.Words + " (" + c.Code + ")"
}

// diagnosticPreview keeps the first line of a diagnostic within 120 characters, plus an ellipsis when more follows.
func diagnosticPreview(message string) string {
	message = strings.TrimSpace(message)
	line, more, _ := strings.Cut(message, "\n")
	const limit = 120
	chars := []rune(strings.TrimSpace(line))
	if len(chars) > limit {
		return string(chars[:limit]) + "…"
	}
	if more != "" {
		return string(chars) + "…"
	}
	return string(chars)
}
