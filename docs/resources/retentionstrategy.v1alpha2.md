<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->

# RetentionStrategy

## Overview

How long a tier's points are kept: windows, each keeping the points it selects of the named plan copies for a while. A copy is never kept longer than its store's lock; after that the provider's lifecycle disposes of it.

- API version: `backup.yoink-backup.org/v1alpha2`
- Kind: `RetentionStrategy`
- Plural: `retentionstrategies`
- Scope: the cluster

This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit
together, and the [resources](../resources.md) page lists them all.

## spec

The windows that keep a tier's points and how they are counted.

| Field | Type | Description |
| --- | --- | --- |
| `spec.engine` | string | calendar/v1: the windows are counted in calendar periods. Required. One of `calendar/v1`. |
| `spec.timezone` | string | The windows' time zone; UTC. One of `UTC`. |
| `spec.windows` | list of object | The windows; a point is kept as long as the longest window that selects it. Required. |
| `spec.windows[].copies` | list of string | The plan copies, by name, the window keeps points of. Required. |
| `spec.windows[].keepFor` | string | Requested recovery window. Independent data-class disposal ceilings still apply. Required. |
| `spec.windows[].select` | object | Which points the window keeps: every sealed point, or the first sealed in each calendar day, week, month or year. Required. |
| `spec.windows[].select.everySealedPoint` | boolean | Keeps every sealed point. One of `true`. |
| `spec.windows[].select.firstSealedIn` | string | Keeps the first point sealed in each such period. One of `calendarDay`, `calendarWeek`, `calendarMonth`, `calendarYear`. |
