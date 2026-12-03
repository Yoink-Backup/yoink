package api

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// RestoredNothing is the outcome reason of a restore that ended without restoring an object of its point: its
// procedure's restoredCount output (spec.restoredCount) reported "0". The restore succeeded; the reason says that it
// took nothing, so that it is never mistaken for a full one.
const RestoredNothing = "RestoredNothing"

// RestoredCountOutput is the name of the step output that counts what a procedure's restore wrote
// (spec.restoredCount.output), "" when the procedure declares none.
func RestoredCountOutput(procedure *unstructured.Unstructured) string {
	if procedure == nil {
		return ""
	}
	name, _, _ := unstructured.NestedString(procedure.Object, "spec", "restoredCount", "output")
	return name
}

// NothingRestored reports whether outputs, the outputs a restore's steps reported, say that it restored nothing: the
// procedure's restoredCount output is among them and is "0".
func NothingRestored(output string, outputs map[string]string) bool {
	value, ok := outputs[output]
	return output != "" && ok && value == "0"
}
