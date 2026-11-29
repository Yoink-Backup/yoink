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
{{- $driver := .driver | default "s3" }}
{{- if not (has $driver (list "s3" "azureBlob" "gcs")) }}
{{- fail (printf "storageCatalog.sites.%s.driver: s3, azureBlob or gcs, not %s" $name $driver) }}
{{- end }}
{{- if not (has (.credential | default "identity") (list "identity" "accountKey")) }}
{{- fail (printf "storageCatalog.sites.%s.credential: identity or accountKey" $name) }}
{{- end }}
{{- if and (eq (.credential | default "identity") "accountKey") (ne $driver "azureBlob") }}
{{- fail (printf "storageCatalog.sites.%s.credential: only an azureBlob site takes an account key" $name) }}
{{- end }}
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

{{- /* --s3-endpoint=<region>=<base URL> of every region of the sites, --s3-path-style when storageCatalog.pathStyle,
and --driver=<site>=<driver> and --account-key=<site> of each site that another driver than s3 reaches;
one argument per line, each a YAML list item. */ -}}
{{- define "yoink.storeFlags" -}}
{{- $regions := dict }}
{{- $sites := include "yoink.sites" .root | fromJson }}
{{- range values $sites }}{{ $_ := set $regions .region (trimSuffix "/" .endpoint) }}{{ end }}
{{- range $region := keys $regions | sortAlpha }}
- {{ printf "--s3-endpoint=%s=%s" $region (get $regions $region) | quote }}
{{- end }}
{{- if .root.Values.storageCatalog.pathStyle }}
- --s3-path-style
{{- end }}
{{- range $name := keys $sites | sortAlpha }}
{{- $site := get $sites $name }}
{{- if ne ($site.driver | default "s3") "s3" }}
- {{ printf "--driver=%s=%s" $name $site.driver | quote }}
{{- if eq ($site.credential | default "identity") "accountKey" }}
- {{ printf "--account-key=%s" $name | quote }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}

{{- /* The broker's in-region repositories: the capture site's driver, endpoint and addressing, one argument per line. */ -}}
{{- define "yoink.brokerStoreFlags" -}}
{{- $capture := include "yoink.captureSite" .root | fromJson }}
- {{ printf "--driver=%s" ($capture.driver | default "s3") | quote }}
- {{ printf "--endpoint=%s" (trimSuffix "/" $capture.endpoint) | quote }}
{{- if and .root.Values.storageCatalog.pathStyle (eq ($capture.driver | default "s3") "s3") }}
- --path-style
{{- end }}
{{- if eq ($capture.credential | default "identity") "accountKey" }}
- --account-key
{{- end }}
{{- end -}}

{{- /* The items of a key Secret laid out as the program reads keys (config.Key): per site a directory <site> with the
files access_key and secret_key, from the Secret's keys <site>_access_key and <site>_secret_key (dict "root" "only"). */ -}}
{{- define "yoink.keyItems" -}}
{{- $sites := ternary (list (include "yoink.captureSite" .root | fromJson)) (values (include "yoink.sites" .root | fromJson)) (eq (.only | default "") "capture") }}
{{- $identity := dict }}
{{- range $sites }}{{ $_ := set $identity .name (and (eq (.driver | default "s3") "azureBlob") (ne (.credential | default "identity") "accountKey")) }}{{ end }}
items:
{{- range $name := (include "yoink.siteNames" (dict "sites" $sites) | fromJsonArray) }}
{{- if get $identity $name }}
  {{- /* a client identity scoped to the site's containers: an Entra ID service principal and its secret */}}
  - { key: {{ printf "%s_tenant_id" $name }}, path: {{ printf "%s/tenant_id" $name }} }
  - { key: {{ printf "%s_client_id" $name }}, path: {{ printf "%s/client_id" $name }} }
  - { key: {{ printf "%s_client_secret" $name }}, path: {{ printf "%s/client_secret" $name }} }
{{- else }}
  - { key: {{ printf "%s_access_key" $name }}, path: {{ printf "%s/access_key" $name }} }
  - { key: {{ printf "%s_secret_key" $name }}, path: {{ printf "%s/secret_key" $name }} }
{{- end }}
{{- end }}
{{- end -}}

{{- /* The names of sites (dict "sites" <list of sites>), sorted, as a JSON array. */ -}}
{{- define "yoink.siteNames" -}}
{{- $names := list }}
{{- range .sites }}{{ $names = append $names .name }}{{ end }}
{{- toJson ($names | sortAlpha) }}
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
