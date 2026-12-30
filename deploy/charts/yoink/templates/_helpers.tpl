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

{{- /* The sites whose copies restore tests read besides the capture site's (broker.testSites) by name, as JSON. */ -}}
{{- define "yoink.testSites" -}}
{{- $out := dict }}
{{- $sites := include "yoink.sites" . | fromJson }}
{{- range .Values.broker.testSites }}
{{- if eq . $.Values.storageCatalog.captureSite }}
{{- fail (printf "broker.testSites: %s is the capture site, whose copies the broker reads with keys.writer" .) }}
{{- end }}
{{- $_ := set $out . (required (printf "broker.testSites: no site %s in storageCatalog.sites" .) (get $sites .)) }}
{{- end }}
{{- toJson $out }}
{{- end -}}

{{- /* How many days a point surely stays kept at a site (dict "root" "site"), for the restore tests that pick an older one:
its points store's lock, and no longer than the objects store's lock of the objects a point reuses (30 days less than its
own). */ -}}
{{- define "yoink.keptDays" -}}
{{- $locks := dict }}
{{- range .site.stores }}{{ $_ := set $locks .class (int .days) }}{{ end }}
{{- $points := int (get $locks .root.Values.broker.pointsClass) }}
{{- $objects := int (get $locks .root.Values.storageCatalog.objectsClass) }}
{{- max 0 (min $points (sub $objects 30)) }}
{{- end -}}

{{- /* A site's bucket of one store class (dict "site" <site> "class" <class>). */ -}}
{{- define "yoink.bucket" -}}
{{- $bucket := "" }}
{{- range .site.stores }}{{ if eq .class $.class }}{{ $bucket = .bucket }}{{ end }}{{ end }}
{{- required (printf "storageCatalog.sites.%s: no store of class %s" .site.name .class) $bucket }}
{{- end -}}

{{- /* --region-endpoint=<region>=<base URL> of every region of the sites, --s3-path-style when storageCatalog.pathStyle,
and --driver=<site>=<driver> and --account-key=<site> of each site that another driver than s3 reaches;
one argument per line, each a YAML list item. */ -}}
{{- define "yoink.storeFlags" -}}
{{- $regions := dict }}
{{- $sites := include "yoink.sites" .root | fromJson }}
{{- range values $sites }}{{ $_ := set $regions .region (trimSuffix "/" .endpoint) }}{{ end }}
{{- range $region := keys $regions | sortAlpha }}
- {{ printf "--region-endpoint=%s=%s" $region (get $regions $region) | quote }}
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
files access_key and secret_key, from the Secret's keys <site>_access_key and <site>_secret_key (dict "root" "only": the
"capture" site, the "test" sites of broker.testSites, or every site). */ -}}
{{- define "yoink.keyItems" -}}
{{- $sites := list }}
{{- if eq (.only | default "") "capture" }}
{{- $sites = list (include "yoink.captureSite" .root | fromJson) }}
{{- else }}
{{- $sites = values (include (ternary "yoink.testSites" "yoink.sites" (eq (.only | default "") "test")) .root | fromJson) }}
{{- end }}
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

{{- /* platform.json of the copier and the reader (internal/config): the cluster, the capture site, the tier of a point
whose tier is gone, the store class of the objects that points reference and the copier's delay budget per write. Every
store, bucket and endpoint comes from the placement's kinds, which they read from the API server. */ -}}
{{- define "yoink.platformJson" -}}
{{- $platform := dict
    "cluster" (required "cluster.name" .Values.cluster.name)
    "captureSite" (include "yoink.captureSite" . | fromJson).name
    "defaultTier" (required "storageCatalog.defaultTier" .Values.storageCatalog.defaultTier)
    "objectsClass" (required "storageCatalog.objectsClass" .Values.storageCatalog.objectsClass)
    "copyBudgetSeconds" (int (required "copier.copyBudgetSeconds" .Values.copier.copyBudgetSeconds)) }}
{{- toJson $platform }}
{{- end -}}

{{- /* the common labels of every object */ -}}
{{- define "yoink.labels" -}}
app.kubernetes.io/part-of: yoink
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | quote }}
{{- end -}}

{{- /* The coordinator's own ServiceAccounts in the DataSets' namespaces, comma-separated: its steps' (yoink-step,
yoink-prepare, yoink-seal, yoink-fetch) and its target services' (yoink-target). */ -}}
{{- define "yoink.coordinatorAccounts" -}}
yoink-step,yoink-prepare,yoink-seal,yoink-fetch,yoink-target
{{- end }}

{{/* The procedure catalog as JSON: the entries of the enabled recipes (values recipes, the chart's recipes/<name>.yaml),
with the values' procedureCatalog merged over them key by key (yoink.mergeOver), so that the values win. A recipe
enabled without a recipe it requires, or one the chart does not hold, fails the chart. */}}
{{- define "yoink.procedureCatalog" -}}
{{- $catalog := dict }}
{{- range $name, $recipe := .Values.recipes }}
{{- if $recipe.enabled }}
{{- $file := $.Files.Get (printf "recipes/%s.yaml" $name) }}
{{- if not $file }}
{{- fail (printf "recipes.%s: the chart holds no recipe %s" $name $name) }}
{{- end }}
{{- $content := fromYaml $file }}
{{- range $content.requires }}
{{- if not (dig . "enabled" false $.Values.recipes) }}
{{- fail (printf "recipes.%s requires recipes.%s, which is not enabled" $name .) }}
{{- end }}
{{- end }}
{{- $catalog = include "yoink.mergeOver" (list $catalog ($content.procedureCatalog | default dict)) | fromJson }}
{{- end }}
{{- end }}
{{- include "yoink.mergeOver" (list $catalog .Values.procedureCatalog) }}
{{- end -}}

{{/* (list base over) as JSON: base with over's keys, each map of over merged into base's map of the same key, any other
value replacing base's. */}}
{{- define "yoink.mergeOver" -}}
{{- $out := deepCopy (index . 0) }}
{{- range $key, $value := index . 1 }}
{{- $base := get $out $key }}
{{- if and (kindIs "map" $value) (kindIs "map" $base) }}
{{- $_ := set $out $key (include "yoink.mergeOver" (list $base $value) | fromJson) }}
{{- else }}
{{- $_ := set $out $key $value }}
{{- end }}
{{- end }}
{{- toJson $out }}
{{- end -}}
{{- /* non-empty when a plan declares a preservation class, and so preservations exist (templates/preservations.yaml) */ -}}
{{- define "yoink.preserves" -}}
{{- with .Values.storageCatalog }}{{- range .plans }}{{- if .preservation }}true{{- end }}{{- end }}{{- end }}
{{- end }}
