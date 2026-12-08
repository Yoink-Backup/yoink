// Package chart holds the tests of the Helm chart deploy/charts/yoink, which render it with helm: they are skipped
// where helm is not installed, and the pipeline's chart job runs them with it. It also reads a procedure catalog of
// the chart's values (Catalog) as the chart renders it, for tests that need its objects without helm.
package chart
