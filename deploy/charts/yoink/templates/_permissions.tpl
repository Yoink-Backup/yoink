{{- /* Generated from internal/permissions/declared by internal/permissions.ChartRules: do not edit. Each role's
rules, as its component's tests record its Kubernetes API requests; YOINK_UPDATE_CHART=1 go test ./internal/permissions
rewrites this file. */ -}}

{{- define "yoink.rules.backup-broker.cluster" -}}
- apiGroups:
  - authentication.k8s.io
  resources:
  - tokenreviews
  verbs:
  - create
- apiGroups:
  - authorization.k8s.io
  resources:
  - subjectaccessreviews
  verbs:
  - create
- apiGroups:
  - ""
  resources:
  - events
  verbs:
  - create
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - restores
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - get
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backups
  verbs:
  - get
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backuptiers
  verbs:
  - get
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - clusterbackupimports
  verbs:
  - get
{{- end -}}

{{- define "yoink.rules.backup-broker.namespace" -}}
- apiGroups:
  - ""
  resources:
  - secrets
  verbs:
  - get
{{- end -}}

{{- define "yoink.rules.backup-broker.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-api.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - get
- apiGroups:
  - authentication.k8s.io
  resources:
  - tokenreviews
  verbs:
  - create
- apiGroups:
  - authorization.k8s.io
  resources:
  - subjectaccessreviews
  verbs:
  - create
{{- end -}}

{{- define "yoink.rules.yoink-api.namespace" -}}
- apiGroups:
  - ""
  resourceNames:
  - extension-apiserver-authentication
  resources:
  - configmaps
  verbs:
  - get
  - list
  - watch
{{- end -}}

{{- define "yoink.rules.yoink-api.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-coordinator.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backuptiers
  verbs:
  - get
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - get
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets/status
  verbs:
  - patch
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupquotas
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupquotas/status
  verbs:
  - patch
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backups
  verbs:
  - get
  - list
  - watch
  - create
  - delete
  - patch
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backups/status
  verbs:
  - update
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - restores
  verbs:
  - get
  - list
  - watch
  - create
  - delete
  - patch
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - restores/status
  verbs:
  - update
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupenrollmentpolicies
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - externalpointpolicies
  verbs:
  - get
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - externalpointpolicies/status
  verbs:
  - patch
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - clusterbackupimports
  verbs:
  - get
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - clusterbackupimports/status
  verbs:
  - update
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupprocedures
  - clusterbackupprocedures
  - backupruntimes
  - clusterbackupruntimes
  - recoverytargetprofiles
  - clusterrecoverytargetprofiles
  verbs:
  - get
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupruntimes
  - clusterbackupruntimes
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupprocedures
  - clusterbackupprocedures
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupprocedures/status
  - clusterbackupprocedures/status
  - backupruntimes/status
  - clusterbackupruntimes/status
  verbs:
  - update
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - clusterbackupgrants
  - clusterbindingformats
  - clusterrecoveryservices
  - recoveryservices
  verbs:
  - get
- apiGroups:
  - ""
  resources:
  - namespaces
  verbs:
  - get
- apiGroups:
  - apps
  resources:
  - deployments
  - statefulsets
  verbs:
  - get
- apiGroups:
  - ""
  resources:
  - serviceaccounts
  verbs:
  - create
- apiGroups:
  - ""
  resourceNames:
  - yoink-step
  - yoink-prepare
  - yoink-seal
  - yoink-fetch
  - yoink-target
  resources:
  - serviceaccounts
  verbs:
  - get
- apiGroups:
  - ""
  resources:
  - persistentvolumeclaims
  verbs:
  - get
  - create
  - delete
- apiGroups:
  - ""
  resources:
  - persistentvolumes
  verbs:
  - get
- apiGroups:
  - storage.k8s.io
  resources:
  - storageclasses
  verbs:
  - get
  - list
- apiGroups:
  - ""
  resources:
  - configmaps
  verbs:
  - get
  - create
  - delete
- apiGroups:
  - ""
  resources:
  - secrets
  verbs:
  - get
  - create
  - delete
  - deletecollection
- apiGroups:
  - ""
  resources:
  - pods
  verbs:
  - get
  - list
  - watch
  - create
  - delete
  - deletecollection
- apiGroups:
  - ""
  resources:
  - pods/log
  verbs:
  - get
- apiGroups:
  - ""
  resources:
  - services
  verbs:
  - get
  - create
  - delete
- apiGroups:
  - ""
  resources:
  - events
  verbs:
  - create
  - patch
- apiGroups:
  - batch
  resources:
  - jobs
  verbs:
  - get
  - list
  - watch
  - create
  - update
  - delete
- apiGroups:
  - snapshot.storage.k8s.io
  resources:
  - volumesnapshots
  verbs:
  - get
  - create
  - delete
- apiGroups:
  - rbac.authorization.k8s.io
  resources:
  - rolebindings
  verbs:
  - create
- apiGroups:
  - rbac.authorization.k8s.io
  resourceNames:
  - yoink-step
  - yoink-prepare
  resources:
  - rolebindings
  verbs:
  - get
- apiGroups:
  - rbac.authorization.k8s.io
  resourceNames:
  - yoink-step-claim-pods
  resources:
  - clusterroles
  verbs:
  - bind
- apiGroups:
  - archive.yoink-backup.org
  resources:
  - steplogs
  verbs:
  - create
  - deletecollection
- apiGroups:
  - apiextensions.k8s.io
  resources:
  - customresourcedefinitions
  verbs:
  - get
{{- end -}}

{{- define "yoink.rules.yoink-coordinator.namespace" -}}
- apiGroups:
  - ""
  resources:
  - configmaps
  verbs:
  - list
- apiGroups:
  - coordination.k8s.io
  resources:
  - leases
  verbs:
  - get
  - list
  - create
  - update
  - delete
- apiGroups:
  - ""
  resourceNames:
  - yoink-recovery-bundle
  resources:
  - configmaps
  verbs:
  - update
- apiGroups:
  - ""
  resources:
  - configmaps
  verbs:
  - update
- apiGroups:
  - ""
  resources:
  - secrets
  verbs:
  - list
- apiGroups:
  - rbac.authorization.k8s.io
  resources:
  - rolebindings
  verbs:
  - get
- apiGroups:
  - rbac.authorization.k8s.io
  resourceNames:
  - yoink-step-claim-tickets
  resources:
  - clusterroles
  verbs:
  - bind
{{- end -}}

{{- define "yoink.rules.yoink-coordinator.subjects" -}}
["get","list","create"]
{{- end -}}

{{- define "yoink.rules.yoink-coordinator-api-tokens.cluster" -}}
- apiGroups:
  - ""
  resources:
  - serviceaccounts/token
  verbs:
  - create
{{- end -}}

{{- define "yoink.rules.yoink-coordinator-api-tokens.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-coordinator-api-tokens.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-enrollment.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupenrollmentpolicies
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backuptiers
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupquotas
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupprocedures
  - clusterbackupprocedures
  verbs:
  - get
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - get
  - list
  - create
  - update
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - delete
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - externalpointpolicies/status
  verbs:
  - update
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - externalpointpolicies
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets/status
  verbs:
  - update
- apiGroups:
  - ""
  resources:
  - namespaces
  verbs:
  - get
{{- end -}}

{{- define "yoink.rules.yoink-enrollment.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-enrollment.subjects" -}}
["list"]
{{- end -}}

{{- define "yoink.rules.yoink-placement-read.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backuptiers
  - backupplans
  - backupsites
  - backupstores
  - retentionstrategies
  verbs:
  - list
{{- end -}}

{{- define "yoink.rules.yoink-placement-read.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-placement-read.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-preservation-reader.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - preservations
  verbs:
  - list
{{- end -}}

{{- define "yoink.rules.yoink-preservation-reader.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-preservation-reader.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-preservations.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - preservations
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - preservations/status
  verbs:
  - update
- apiGroups:
  - ""
  resources:
  - events
  verbs:
  - create
{{- end -}}

{{- define "yoink.rules.yoink-preservations.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-preservations.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-reader.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - list
{{- end -}}

{{- define "yoink.rules.yoink-reader.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-reader.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-restore-admission.cluster" -}}
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - datasets
  verbs:
  - get
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupenrollmentpolicies
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backuptiers
  verbs:
  - list
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - backupprocedures
  - clusterbackupprocedures
  verbs:
  - get
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - clusterbackupimports
  verbs:
  - get
- apiGroups:
  - backup.yoink-backup.org
  resources:
  - externalpointpolicies
  verbs:
  - get
- apiGroups:
  - ""
  resources:
  - namespaces
  verbs:
  - get
- apiGroups:
  - authorization.k8s.io
  resources:
  - subjectaccessreviews
  verbs:
  - create
{{- end -}}

{{- define "yoink.rules.yoink-restore-admission.namespace" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-restore-admission.subjects" -}}
["get","list"]
{{- end -}}

{{- define "yoink.rules.yoink-step-claim-pods.cluster" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-step-claim-pods.namespace" -}}
- apiGroups:
  - ""
  resources:
  - pods
  verbs:
  - get
{{- end -}}

{{- define "yoink.rules.yoink-step-claim-pods.subjects" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-step-claim-tickets.cluster" -}}
[]
{{- end -}}

{{- define "yoink.rules.yoink-step-claim-tickets.namespace" -}}
- apiGroups:
  - coordination.k8s.io
  resources:
  - leases
  verbs:
  - get
  - update
{{- end -}}

{{- define "yoink.rules.yoink-step-claim-tickets.subjects" -}}
[]
{{- end -}}
