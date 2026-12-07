# Yoink! enrollment qualification

## Overview

Before rollout, an operator can preview registration decisions using their Kubernetes identity.

```sh
yoink preview-enrollment --cluster staging --context staging --policy postgres-policy.yaml
```

The optional YAML or JSON proposal replaces a live policy of the same name for this evaluation. All other active policies still participate. The report identifies the subject, policy, tier and registration decision. It lists unserved subject kinds and distinguishes a prospective registration from a name already occupied by another DataSet. When `bindingAPIServed` is false, the preview can still inspect existing v1alpha1 registrations. Running the preview changes no resources and starts no jobs. Coverage still needs independent backup and restore evidence.

The in-cluster `enrollment --cluster <installation-name>` command reads every admin-owned v1alpha2 BackupEnrollmentPolicy and discovers matching Kubernetes instances through the metadata API. It registers eligible subjects as v1alpha2 DataSets. Supply `--once` for one reconciliation. The default interval is one minute. Install the procedure, enrollment and procedure-bound DataSet schemas first. Use a service account with list access to policies and DataSets, get access to the selected procedures and namespaces, list access to the selected subject resources, create access to DataSets in the target namespaces and update access to their status. Kubernetes authorizes list requests to subject kinds even for metadata-only reads. Restrict those permissions to the selected kinds and namespaces.

An instance annotation wins over a namespace annotation and the cluster default. A policy's `instanceTierAnnotation` and `namespaceTierAnnotation` each name an annotation key (`key`) whose value chooses the subject's tier by a BackupTier's exact name, in the same order: the subject's own annotation, then its namespace's, then `tierAssignment`'s `byCluster` and `otherwise`. A value that names no BackupTier leaves the DataSet `InvalidAnnotation`, and a changed annotation changes the DataSet's tier at the next pass. The administrators define the BackupTiers; an operator only chooses one. With a tier annotation the service account also needs list access to `backuptiers`. An opt-out retains the DataSet, source UID and prior points. Conflicting policies, occupied names, missing inputs, replacement of a previously registered UID, and a procedure that does not accept the subject prevent automatic registration or appear as an enrollment finding. Where a policy requires an explicit DataSet, the operator supplies the subject, local inputs and procedure. A procedure-bound DataSet can have a different name from its subject.

`status.enrollment` records the decision, policy, tier and source UID where applicable. The registration controller starts no jobs. An executor must independently check current policy, resource identity, procedure and binding grants before acting.

The coordinator's leader serves the coverage: each pass it reads the same decisions as `preview-enrollment` and serves
`yoink_enrollment_subject{dataset, subject_kind, subject_name, policy, tier, state}` (1 per subject a policy selects;
`dataset` is `<namespace>/<name>`) and `yoink_enrollment_coverage_timestamp_seconds`. Only a `Registered` subject has a
DataSet the coordinator runs; `Disabled` is an opt-out, and `ObservedOnly` an opt-out whose store has an External
DataSet, so someone else's points of it are observed. The chart's alert `YoinkSubjectUnprotected`
(`metrics.prometheusRules`) fires when a subject stays in any other state for an hour, such as `WouldRegister` while no
enrollment runner registers it, or `NameConflict`; `YoinkEnrollmentCoverageStale` fires when the coverage is an hour old.
