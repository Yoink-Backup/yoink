# Enrollment qualification

## Overview

Enrollment registers a DataSet for every eligible subject that an admin-owned BackupEnrollmentPolicy selects. This
page lists what `yoink preview-enrollment` reports, what the in-cluster `yoink enrollment` does and needs, how a
subject gets its tier, what prevents a registration, and the coverage metrics, for platform admins who write policies
or operate the enrollment. [Concepts](../concepts.md) says what enrollment is, and
[enroll data](../how-to/enroll-data.md) how to choose a tier.

## The preview

`yoink preview-enrollment` reports the registration decisions before a rollout, with the caller's own Kubernetes
identity:

```text
yoink preview-enrollment --cluster <cluster> [--context <context>] [--policy <policy.yaml>] [--format text|json]
```

- `--policy` is optional: a YAML or JSON proposal that replaces a live policy of the same name for this evaluation. All
  other active policies still participate.
- The report identifies the subject, policy, tier and registration decision. It lists unserved subject kinds and
  distinguishes a prospective registration from a name already occupied by another DataSet.
- The report is text on a terminal and JSON otherwise; `--format` chooses one.
- `bindingAPIServed` in the JSON says whether the cluster serves the v1alpha2 DataSet kind.
- The preview changes no resources and starts no jobs. Coverage still needs independent backup and restore evidence.

## The enrollment

The in-cluster `yoink enrollment --cluster <installation-name>` reads every admin-owned v1alpha2
BackupEnrollmentPolicy, discovers matching Kubernetes instances through the metadata API and registers eligible
subjects as v1alpha2 DataSets. It reconciles every minute by default, and once with `--once`. It needs the
procedure, enrollment and procedure-bound DataSet schemas installed first.

Its service account needs:

| Access | On |
| --- | --- |
| `list` | policies and DataSets |
| `get` | the selected procedures and namespaces |
| `list` | the selected subject resources |
| `create` | DataSets in the target namespaces |
| `update` | the DataSets' status |
| `list` | `backuptiers`, when a policy names a tier annotation |

Kubernetes authorizes list requests to subject kinds even for metadata-only reads, so those permissions are meant to
be restricted to the selected kinds and namespaces.

## How a subject gets its tier

A policy's `instanceTierAnnotation` and `namespaceTierAnnotation` each name an annotation key (`key`) whose value
chooses the subject's tier by a BackupTier's exact name. The first of these that is set wins:

1. the subject's own annotation,
2. its namespace's annotation,
3. the policy's `tierAssignment`: `byCluster`, then `otherwise`.

Platform admins define the BackupTiers; an app operator only chooses one. A changed annotation changes the DataSet's
tier at the next reconciliation.

## What prevents a registration

| Case | Result |
| --- | --- |
| An annotation value names no BackupTier | The DataSet is left `InvalidAnnotation` |
| An opt-out | The DataSet, its source UID and its prior points are retained |
| Conflicting policies, an occupied name, missing inputs, the replacement of a previously registered UID, a procedure that does not accept the subject | No automatic registration, or an enrollment finding |
| A policy requires an explicit DataSet | The operator supplies the subject, local inputs and procedure. A procedure-bound DataSet can have a different name from its subject |

`status.enrollment` records the decision, policy, tier and source UID where applicable. `yoink enrollment`
starts no Jobs. An executor must independently check current policy, resource identity, procedure and binding grants
before acting.

## Coverage metrics and alerts

Each pass, the coordinator's leader computes the decisions `preview-enrollment` reports and serves them as metrics:

| Metric | Meaning |
| --- | --- |
| `yoink_enrollment_subject{dataset, subject_kind, subject_name, policy, tier, state}` | 1 per subject a policy selects; `dataset` is `<namespace>/<name>` |
| `yoink_enrollment_coverage_timestamp_seconds` | When the coverage was last read |

| State | Meaning |
| --- | --- |
| `Registered` | The subject has a DataSet the coordinator schedules. A subject in any other state has none |
| `Disabled` | An opt-out |
| `ObservedOnly` | An opt-out whose store has an External DataSet, so someone else's points of it are observed |
| Any other, such as `WouldRegister` (no `yoink enrollment` registers the subject) or `NameConflict` | No DataSet the coordinator schedules: `YoinkSubjectUnprotected` fires after an hour |

The console's Coverage page and its MCP tool `backup_coverage` list these subjects with what each state means, read
with the person's own sign-in ([stores without a backup](web-status-and-api.md#stores-without-a-backup)).

With `metrics.prometheusRules` the chart alerts with `YoinkSubjectUnprotected` when a subject stays in any state other
than the first three for an hour, and with `YoinkEnrollmentCoverageStale` when the coverage is an hour old.
