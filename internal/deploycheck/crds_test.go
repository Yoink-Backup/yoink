package deploycheck

import (
	"strings"
	"testing"
	"testing/fstest"
)

// widgetCRD is a CRD of widgets that serves v1 and, when withV2, v2, with the extra fields of status.
func widgetCRD(status string, withV2 bool) string {
	version := func(name string) string {
		return `
    - name: ` + name + `
      served: true
      storage: ` + map[bool]string{true: "true", false: "false"}[name == "v1"] + `
      schema:
        openAPIV3Schema:
          type: object
          properties:
            spec:
              type: object
              properties:
                size: {type: integer}
            status:
              type: object
              properties:
                phase: {type: string, enum: [Pending, Done]}` + status
	}
	versions := version("v1")
	if withV2 {
		versions += version("v2")
	}
	return `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: widgets.example.org}
spec:
  group: example.org
  names: {kind: Widget, plural: widgets}
  scope: Namespaced
  versions:` + versions
}

const gadgetCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: gadgets.example.org}
spec:
  group: example.org
  names: {kind: Gadget, plural: gadgets}
  scope: Cluster
  versions:
    - name: v1
      served: true
      storage: true
      schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}`

const exposedUntil = `
                exposedUntil: {type: string, format: date-time}`

// withCRDs is the test program with a build whose CRDs are widgets (status.exposedUntil, v1 and v2) and gadgets.
func withCRDs() Program {
	p := program()
	p.CRDs = fstest.MapFS{
		"example.org_widgets.yaml": {Data: []byte(widgetCRD(exposedUntil, true))},
		"example.org_gadgets.yaml": {Data: []byte(gadgetCRD)},
	}
	return p
}

func checkCRDs(t *testing.T, crds ...string) ([]string, error) {
	t.Helper()
	return Check(strings.NewReader(render("copier", `{"cluster":"a"}`, crds...)), image, withCRDs())
}

// The build's own CRDs pass, and so do newer ones that take more; a render that carries none of them applies the CRDs
// another way and is not compared.
func TestCRDsThatTakeEveryFieldOfTheBuildPass(t *testing.T) {
	for name, crds := range map[string][]string{
		"the build's": {widgetCRD(exposedUntil, true), gadgetCRD},
		"newer":       {widgetCRD(exposedUntil+"\n                extra: {type: boolean}", true), gadgetCRD},
	} {
		lines, err := checkCRDs(t, crds...)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if want := "ok the schemas of the render's CRDs in the 3 versions the build serves"; lines[len(lines)-1] != want {
			t.Errorf("%s: lines %q, want the last %q", name, lines, want)
		}
	}
	lines, err := checkCRDs(t)
	if err != nil || strings.Contains(strings.Join(lines, "\n"), "CRDs") {
		t.Errorf("no CRDs in the render: %v, %q", err, lines)
	}
}

// A field the build writes or reads that the render's CRD lacks, a type it changes, a value it no longer takes and a
// CRD or version the render does not serve fail, each named by CRD, version and path.
func TestCRDsThatLackWhatTheBuildWritesFail(t *testing.T) {
	for name, c := range map[string]struct {
		crds []string
		want []string
	}{
		"a field it lacks": {[]string{widgetCRD("", true), gadgetCRD},
			[]string{"widgets.example.org v1 .status.exposedUntil: removed", "widgets.example.org v2 .status.exposedUntil: removed"}},
		// a root that keeps unknown fields still prunes below the fields it names
		"a field it lacks below a free root": {[]string{strings.Replace(widgetCRD("", true), "type: object\n          properties:", "type: object\n          x-kubernetes-preserve-unknown-fields: true\n          properties:", 1), gadgetCRD},
			[]string{"widgets.example.org v1 .status.exposedUntil: removed"}},
		"another type": {[]string{strings.Replace(widgetCRD(exposedUntil, true), "size: {type: integer}", "size: {type: string}", 1), gadgetCRD},
			[]string{"widgets.example.org v1 .spec.size: type integer becomes string"}},
		"a narrower enum": {[]string{strings.Replace(widgetCRD(exposedUntil, true), "[Pending, Done]", "[Pending]", 1), gadgetCRD},
			[]string{"widgets.example.org v1 .status.phase: no longer takes Done"}},
		"a missing version": {[]string{widgetCRD(exposedUntil, false), gadgetCRD},
			[]string{"the render serves no widgets.example.org v2, which the build needs"}},
		"a missing CRD": {[]string{widgetCRD(exposedUntil, true)},
			[]string{"the render serves no gadgets.example.org, which the build needs"}},
	} {
		_, err := checkCRDs(t, c.crds...)
		if err == nil {
			t.Errorf("%s: passes", name)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %v, want %q", name, err, w)
			}
		}
	}
}

// A CRD the chart renders only for a feature the hosting turns on is not missed, and is compared where it is rendered.
func TestAnOptionalCRDTheRenderLeavesOutIsNotMissed(t *testing.T) {
	p := withCRDs()
	p.CRDs.(fstest.MapFS)["backup.yoink-backup.org_preservations.yaml"] = &fstest.MapFile{
		Data: []byte(strings.ReplaceAll(gadgetCRD, "gadgets.example.org", "preservations.backup.yoink-backup.org"))}
	lines, err := Check(strings.NewReader(render("copier", `{"cluster":"a"}`, widgetCRD(exposedUntil, true), gadgetCRD)), image, p)
	if err != nil {
		t.Fatalf("%v, %q", err, lines)
	}
}
