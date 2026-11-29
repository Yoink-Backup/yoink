{{- /* the pod and container security of every component: yoink's image runs as 10001 on an empty base */ -}}
{{- define "yoink.podSecurity" -}}
runAsNonRoot: true
runAsUser: 10001
runAsGroup: 10001
fsGroup: 10001
seccompProfile: { type: RuntimeDefault }
{{- end -}}

{{- define "yoink.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: { drop: [ALL] }
{{- end -}}

{{- /* a structure from JSON as a CEL literal: every map value wrapped in dyn(), since CEL's type checker refuses a map
literal whose values differ in type (a string beside a list) */ -}}
{{- define "yoink.cel" -}}
{{- if kindIs "map" . -}}
{ {{- range $i, $k := keys . | sortAlpha }}{{ if $i }}, {{ end }}{{ toJson $k }}: dyn({{ include "yoink.cel" (get $ $k) }}){{ end -}} }
{{- else if kindIs "slice" . -}}
[ {{- range $i, $v := . }}{{ if $i }}, {{ end }}{{ include "yoink.cel" $v }}{{ end -}} ]
{{- else -}}
{{ toJson . }}
{{- end -}}
{{- end -}}

{{- /* The platform's API group as a JSON list (internal/api). */ -}}
{{- define "yoink.apiGroups" -}}
["backup.yoink-backup.org"]
{{- end -}}

{{/* Exact resources used for metadata discovery by enrollment and restore admission. */}}
{{- define "yoink.enrollmentSubjectReads" -}}
{{- range .Values.enrollment.clusterSubjectReads }}
{{- if not (and (hasKey . "group") (regexMatch "^([a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$" .group) (regexMatch "^[a-z][a-z0-9-]*$" (.resource | default ""))) }}
{{- fail "enrollment.clusterSubjectReads requires an exact API group and plural resource name" }}
{{- end }}
- {apiGroups: [{{ .group | quote }}], resources: [{{ .resource | quote }}], verbs: [list]}
{{- end }}
{{- end -}}

{{/* Exact API operations that require subject authorization. */}}
{{- define "yoink.procedureRestoreMatch" -}}
(request.operation == 'CREATE' && request.resource.version == 'v1alpha2') || (request.operation == 'UPDATE' && [object, oldObject].exists(o, o != null && (has(dyn(o.spec).dataSetRef) || has(dyn(o.spec).recoveryPointRef))))
{{- end -}}

{{- define "yoink.restoreReviewerClient" -}}
service: {namespace: {{ .root.Release.Namespace | quote }}, name: yoink-restore-admission, path: {{ .path | quote }}, port: 443}
{{- end -}}

{{- /* A step's attempts in a Backup's or a Restore's status (yoink's api.Attempt): one Pod that ran the
step, as Kubernetes reported it, the newest 16 (api.MaxAttempts). Undeclared, the API server would prune them. */}}
{{- define "yoink.stepAttempts" -}}
attempts:
  type: array
  maxItems: 16
  description: >-
    The Pods that ran the step: where and when, and the container that ended it with its exit code, signal and reason
    (OOMKilled), the reason it waits (ImagePullBackOff) or the Pod's own (Evicted, the Job's DeadlineExceeded).
  items:
    type: object
    required: [pod]
    properties:
      pod: {type: string, maxLength: 253}
      node: {type: string, maxLength: 253}
      startedAt: {type: string, format: date-time}
      finishedAt: {type: string, format: date-time}
      container: {type: string, maxLength: 63}
      exitCode: {type: integer, format: int32}
      signal: {type: integer, format: int32}
      reason: {type: string, maxLength: 1024}
      message: {type: string, maxLength: 4096}
{{- end }}

{{- /* A failed step's or run's class in yoink's failure catalog(internal/failure), as a Kubernetes reason. */}}
{{- define "yoink.failureReason" -}}
{type: string, maxLength: 64, pattern: '^[A-Z][A-Za-z]*$'}
{{- end }}

{{- /* A run's request does not change once it is made, but for one stop, which a person may add once (yoink's
spec.stop): a CEL rule on the spec of a Backup or a Restore over every other field it declares, the list given,
each present before exactly when after and then equal. The chart's tests check the list against the declared fields. */}}
{{- define "yoink.celRequestUnchanged" -}}
{{- range $i, $f := . }}{{ if $i }} && {{ end }}(has(self.{{ $f }}) ? has(oldSelf.{{ $f }}) && self.{{ $f }} == oldSelf.{{ $f }} : !has(oldSelf.{{ $f }})){{ end }} &&
(!has(oldSelf.stop) || (has(self.stop) && self.stop == oldSelf.stop))
{{- end }}

{{- /* A request to stop a running Backup or Restore (yoink's spec.stop): who asked, as admission stamps them
(yoink-run-stopper), and why. */}}
{{- define "yoink.runStop" -}}
stop:
  type: object
  description: >-
    A person's request to stop the run, added once while it runs: the coordinator ends the running step, removes what
    the run made and records the run as Stopped by them. requestedBy is the person as the API server authenticated
    them; admission stamps it and refuses another.
  properties:
    requestedBy: {type: string, minLength: 1, maxLength: 256}
    reason: {type: string, maxLength: 1024}
{{- end }}

{{- /* The store kinds as yoink reads them (values storeKinds), each kind and key required. */ -}}
{{- define "yoink.storeKindsJson" -}}
{{- $k := .Values.storeKinds }}
{{- range $name := list "database" "instance" "bucket" }}
{{- $kind := get $k $name }}
{{- range $field := list "group" "version" "resource" "kind" }}
{{- if not (get $kind $field) }}{{ fail (printf "storeKinds.%s.%s" $name $field) }}{{ end }}
{{- end }}
{{- end }}
{{- range $key := list "restoreDatabases" "restoreDatabase" "releaseDatabase" "serveDatabase" "database" }}
{{- if not (get $k.annotations $key) }}{{ fail (printf "storeKinds.annotations.%s" $key) }}{{ end }}
{{- end }}
{{- toJson $k }}
{{- end }}

{{- /* The store kinds' file for a container of yoink that reads stores: its variable, mount and volume. */ -}}
{{- define "yoink.storeKindsEnv" -}}
- { name: YOINK_STORE_KINDS, value: /etc/yoink-store-kinds/store-kinds.json }
{{- end }}
{{- define "yoink.storeKindsMount" -}}
- { name: store-kinds, mountPath: /etc/yoink-store-kinds, readOnly: true }
{{- end }}
{{- define "yoink.storeKindsVolume" -}}
- { name: store-kinds, configMap: { name: backup-store-kinds } }
{{- end }}


{{- /* An image by repository and digest (dict "image" <values> "what" <values path>), required: every component runs a
pinned build. An optional tag goes before the digest (<repository>:<tag>@<digest>), for whoever reads the manifests; the
digest alone decides what runs. */ -}}
{{- define "yoink.imageRef" -}}
{{- $digest := required (printf "%s.digest: the image's sha256 digest" .what) .image.digest }}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" $digest) }}{{ fail (printf "%s.digest must be sha256:<64 hex>" .what) }}{{ end }}
{{- $repository := required (printf "%s.repository" .what) .image.repository }}
{{- with .image.tag }}
{{- if not (regexMatch "^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$" .) }}{{ fail (printf "%s.tag: %s is no image tag" $.what .) }}{{ end }}
{{- $repository = printf "%s:%s" $repository . }}
{{- end }}
{{- printf "%s@%s" $repository $digest }}
{{- end -}}

{{- define "yoink.image" -}}
{{- include "yoink.imageRef" (dict "image" .Values.image "what" "image") }}
{{- end -}}

{{- /* the namespaces where no step, seal or fetch Job of the coordinator runs, as JSON: the system's, the platform's own
and its journal, and coordinator.jobFreeNamespaces. yoink-coordinator-identities reserves the Jobs' accounts in every
other namespace. */ -}}
{{- define "yoink.jobFreeNamespaces" -}}
{{- concat (list "default" "kube-system" "kube-public" "kube-node-lease" .Release.Namespace (required "coordinator.journalNamespace" .Values.coordinator.journalNamespace)) (.Values.coordinator.jobFreeNamespaces | default list) | uniq | toJson }}
{{- end -}}

{{- /* the broker's address as the platform's components and Jobs reach it (--broker) */ -}}
{{- define "yoink.brokerURL" -}}
{{- printf "http://backup-broker.%s.svc:%v" .Release.Namespace .Values.broker.port }}
{{- end -}}

{{- /* The sites of storageCatalog.sites by name, as JSON, each checked: name, region, endpoint and its stores. */ -}}
{{- define "yoink.sites" -}}
{{- $out := dict }}
{{- range required "storageCatalog.sites: the sites where copies lie" .Values.storageCatalog.sites }}
{{- $name := required "storageCatalog.sites: a site's name" .name }}
{{- $_ := required (printf "storageCatalog.sites.%s.region" $name) .region }}
{{- if not (regexMatch "^https?://[^/]+/?$" (required (printf "storageCatalog.sites.%s.endpoint: its object storage's base URL" $name) .endpoint)) }}
{{- fail (printf "storageCatalog.sites.%s.endpoint: a base URL such as https://s3.region-a.example.com" $name) }}
{{- end }}
{{- $_ := set $out $name . }}
{{- end }}
{{- toJson $out }}
{{- end -}}

{{- /* The capture site, where the broker writes: storageCatalog.captureSite, as JSON. */ -}}
{{- define "yoink.captureSite" -}}
{{- $name := required "storageCatalog.captureSite: the site the broker writes captured points to" .Values.storageCatalog.captureSite }}
{{- toJson (required (printf "storageCatalog.captureSite: no site %s in storageCatalog.sites" $name) (get (include "yoink.sites" . | fromJson) $name)) }}
{{- end -}}

{{- /* A site's bucket of one store class (dict "site" <site> "class" <class>). */ -}}
{{- define "yoink.bucket" -}}
{{- $bucket := "" }}
{{- range .site.stores }}{{ if eq .class $.class }}{{ $bucket = .bucket }}{{ end }}{{ end }}
{{- required (printf "storageCatalog.sites.%s: no store of class %s" .site.name .class) $bucket }}
{{- end -}}

{{- /* --s3-endpoint=<region>=<base URL> of every region of the sites (only: the capture site's alone), and
--s3-path-style when storageCatalog.pathStyle; one argument per line, each a YAML list item. */ -}}
{{- define "yoink.s3Flags" -}}
{{- $regions := dict }}
{{- $sites := ternary (list (include "yoink.captureSite" .root | fromJson)) (values (include "yoink.sites" .root | fromJson)) (eq (.only | default "") "capture") }}
{{- range $sites }}{{ $_ := set $regions .region (trimSuffix "/" .endpoint) }}{{ end }}
{{- range $region := keys $regions | sortAlpha }}
- {{ printf "--s3-endpoint=%s=%s" $region (get $regions $region) | quote }}
{{- end }}
{{- if .root.Values.storageCatalog.pathStyle }}
- --s3-path-style
{{- end }}
{{- end -}}

{{- /* The items of a key Secret laid out as the program reads keys: per region a directory <region> with the files
access_key and secret_key, from the Secret's keys <region>_access_key and <region>_secret_key (dict "root" "only"). */ -}}
{{- define "yoink.keyItems" -}}
{{- $regions := dict }}
{{- $sites := ternary (list (include "yoink.captureSite" .root | fromJson)) (values (include "yoink.sites" .root | fromJson)) (eq (.only | default "") "capture") }}
{{- range $sites }}{{ $_ := set $regions .region true }}{{ end }}
items:
{{- range $region := keys $regions | sortAlpha }}
  - { key: {{ printf "%s_access_key" $region }}, path: {{ printf "%s/access_key" $region }} }
  - { key: {{ printf "%s_secret_key" $region }}, path: {{ printf "%s/secret_key" $region }} }
{{- end }}
{{- end -}}

{{- /* The archive buckets of copier.archiveBuckets, each checked, as JSON: the program's archiveBuckets (internal/config). */ -}}
{{- define "yoink.archiveBuckets" -}}
{{- $out := list }}
{{- range .Values.copier.archiveBuckets }}
{{- $b := dict
    "namespace" (required "copier.archiveBuckets.namespace: the data set's namespace" .namespace)
    "dataSet" (required "copier.archiveBuckets.dataSet: the data set's name" .dataSet)
    "tier" (required "copier.archiveBuckets.tier: the tier whose plan's capture copy is the bucket" .tier)
    "prefix" (required "copier.archiveBuckets.prefix: the directory of the sources' directories, ending in /" .prefix) }}
{{- with .sourceSite }}{{ $_ := set $b "sourceSite" . }}{{ end }}
{{- $out = append $out $b }}
{{- end }}
{{- toJson $out }}
{{- end -}}

{{- /* The snapshot repositories of copier.snapshotRepositories by name, each checked, as a JSON list: the program's
snapshotRepositories (internal/config) under "source", and the name and restore test (copier.snapshotRestoreTest with
the repository's restoreTest over it) beside it. */ -}}
{{- define "yoink.snapshotRepositories" -}}
{{- $out := list }}
{{- range $name := keys .Values.copier.snapshotRepositories | sortAlpha }}
{{- $r := get $.Values.copier.snapshotRepositories $name }}
{{- $at := printf "copier.snapshotRepositories.%s" $name }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$" $name) }}
{{- fail (printf "%s: its name, part of CronJob backup-<name>-restore-test, is a DNS label of at most 32 characters" $at) }}
{{- end }}
{{- $source := dict
    "namespace" (required (printf "%s.namespace: the data set's namespace" $at) $r.namespace)
    "dataSet" (required (printf "%s.dataSet: the data set's name" $at) $r.dataSet)
    "tier" (required (printf "%s.tier: the tier whose plan's capture copy is the bucket" $at) $r.tier)
    "prefix" (required (printf "%s.prefix: the repository's directory, ending in /" $at) $r.prefix)
    "latest" (required (printf "%s.latest: the object below prefix that changes last with every new state" $at) $r.latest) }}
{{- with $r.sourceSite }}{{ $_ := set $source "sourceSite" . }}{{ end }}
{{- $test := mergeOverwrite (deepCopy $.Values.copier.snapshotRestoreTest) (deepCopy ($r.restoreTest | default dict)) }}
{{- $out = append $out (dict "name" $name "source" $source "restoreTest" $test) }}
{{- end }}
{{- toJson $out }}
{{- end -}}

{{- /* whether the copier copies other writers' buckets, for which it asks the broker for the recipients */ -}}
{{- define "yoink.copySources" -}}
{{- if or .Values.copier.archiveBuckets .Values.copier.snapshotRepositories }}
{{- if not .Values.copier.enabled }}{{ fail "copier.archiveBuckets and copier.snapshotRepositories need copier.enabled" }}{{ end }}
{{- print "true" }}
{{- end }}
{{- end -}}

{{- /* The data sets whose restore tests run, as a JSON list of <namespace>/<name>: the broker hands the drill's
ServiceAccount their keys and their records' grants (broker --drill-data-set). */ -}}
{{- define "yoink.drillDataSets" -}}
{{- $_ := include "yoink.copySources" . }}
{{- $out := list }}
{{- if .Values.copier.archiveRestoreTest.enabled }}
{{- $buckets := include "yoink.archiveBuckets" . | fromJsonArray }}
{{- if not $buckets }}{{ fail "copier.archiveRestoreTest needs copier.archiveBuckets" }}{{ end }}
{{- range $buckets }}{{ $out = append $out (printf "%s/%s" .namespace .dataSet) }}{{ end }}
{{- end }}
{{- range include "yoink.snapshotRepositories" . | fromJsonArray }}
{{- if .restoreTest.enabled }}{{ $out = append $out (printf "%s/%s" .source.namespace .source.dataSet) }}{{ end }}
{{- end }}
{{- toJson $out }}
{{- end -}}

{{- /* platform.json of the copier, the reader and the drills (internal/config): the cluster, the capture site, the tier
of a point whose tier is gone, the store class of the objects that points reference, the copier's delay budget per write
and the other writers' buckets. Every store, bucket and endpoint comes from the placement's kinds, which they read from
the API server. */ -}}
{{- define "yoink.platformJson" -}}
{{- $platform := dict
    "cluster" (required "cluster.name" .Values.cluster.name)
    "captureSite" (include "yoink.captureSite" . | fromJson).name
    "defaultTier" (required "storageCatalog.defaultTier" .Values.storageCatalog.defaultTier)
    "objectsClass" (required "storageCatalog.objectsClass" .Values.storageCatalog.objectsClass)
    "copyBudgetSeconds" (int (required "copier.copyBudgetSeconds" .Values.copier.copyBudgetSeconds)) }}
{{- with include "yoink.archiveBuckets" . | fromJsonArray }}{{ $_ := set $platform "archiveBuckets" . }}{{ end }}
{{- $repositories := list }}
{{- range include "yoink.snapshotRepositories" . | fromJsonArray }}{{ $repositories = append $repositories .source }}{{ end }}
{{- with $repositories }}{{ $_ := set $platform "snapshotRepositories" . }}{{ end }}
{{- toJson $platform }}
{{- end -}}

{{- /* the common labels of every object */ -}}
{{- define "yoink.labels" -}}
app.kubernetes.io/part-of: yoink
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | quote }}
{{- end -}}
