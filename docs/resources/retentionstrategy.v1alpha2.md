<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# RetentionStrategy

## Overview

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `RetentionStrategy`
- Plural: `retentionstrategies`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

| Field | Type | Description |
| --- | --- | --- |
| `spec.engine` | string | Required. One of `calendar/v1`. |
| `spec.timezone` | string | One of `UTC`. |
| `spec.windows` | list of object | Required. |
| `spec.windows[].copies` | list of string | Required. |
| `spec.windows[].keepFor` | string | Requested recovery window. Independent data-class disposal ceilings still apply. Required. |
| `spec.windows[].select` | object | Required. |
| `spec.windows[].select.everySealedPoint` | boolean | One of `true`. |
| `spec.windows[].select.firstSealedIn` | string | One of `calendarDay`, `calendarWeek`, `calendarMonth`, `calendarYear`. |
