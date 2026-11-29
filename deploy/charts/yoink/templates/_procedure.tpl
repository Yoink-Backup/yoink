{{/* Properties shared by every procedure and both scopes. Paths are confined to named scratch roots.
The action runner must independently bind each resource, grant and verified runtime before execution. */}}
{{- define "yoink.procedure.runtimeRef" -}}
type: object
required: [kind, name]
properties:
  kind: {type: string, enum: [BackupRuntime, ClusterBackupRuntime]}
  name: {type: string, minLength: 1, maxLength: 253}
{{- end -}}

{{- define "yoink.procedure.gvk" -}}
type: object
required: [apiVersion, kind]
properties:
  apiVersion: {type: string, minLength: 1, maxLength: 253}
  kind: {type: string, minLength: 1, maxLength: 128}
{{- end -}}

{{- /* A container's declared size: a procedure step's runtime container or a recovery service's (yoink 0.21). Its
limits of CPU and memory are both required, since a namespace whose quota bounds limits.cpu and limits.memory admits no
container without them; requests are optional (an omitted one is its limit) and never above their limit. */ -}}
{{- define "yoink.resources" -}}
type: object
required: [limits]
description: >-
  The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both required,
  and optional requests within them. Without it, the coordinator's defaults apply.
x-kubernetes-validations:
  - rule: >-
      isQuantity(self.limits.cpu) && isQuantity(self.limits.memory) &&
      quantity(self.limits.cpu).isGreaterThan(quantity('0')) && quantity(self.limits.memory).isGreaterThan(quantity('0'))
    message: The limits of cpu and memory are positive quantities.
  - rule: >-
      !has(self.requests) ||
      ((!has(self.requests.cpu) || (isQuantity(self.requests.cpu) && isQuantity(self.limits.cpu) &&
      quantity(self.requests.cpu).compareTo(quantity(self.limits.cpu)) <= 0)) &&
      (!has(self.requests.memory) || (isQuantity(self.requests.memory) && isQuantity(self.limits.memory) &&
      quantity(self.requests.memory).compareTo(quantity(self.limits.memory)) <= 0)))
    message: A request is a quantity no larger than its limit.
properties:
  limits:
    type: object
    required: [cpu, memory]
    properties:
      cpu: {type: string, minLength: 1, maxLength: 32}
      memory: {type: string, minLength: 1, maxLength: 32}
  requests:
    type: object
    properties:
      cpu: {type: string, minLength: 1, maxLength: 32}
      memory: {type: string, minLength: 1, maxLength: 32}
{{- end -}}

{{- define "yoink.procedure.steps" -}}
type: array
minItems: 1
maxItems: 64
x-kubernetes-list-type: atomic
items:
  type: object
  {{- if eq . "restore" }}
  x-kubernetes-validations:
    - rule: "has(self.exec) != has(self.materialize)"
      message: Choose one command or materialization step.
    - rule: >-
        !has(self.materialize) || !(has(self.runtimeRef) || has(self.env) || has(self.bind)
        || has(self.stdin) || has(self.stdout))
      message: A materialization step takes only its own settings.
  {{- else }}
  required: [exec]
  {{- end }}
  properties:
    exec:
      type: array
      minItems: 1
      maxItems: 256
      items: {type: string, maxLength: 8192}
      x-kubernetes-validations:
        - rule: "size(self[0]) > 0"
          message: A command requires an executable name.
      description: Argument vector. An entire $(parameters.name[*]) argument expands a declared string list.
    runtimeRef: {{ include "yoink.procedure.runtimeRef" . | nindent 6 }}
    writablePaths:
      type: array
      maxItems: 8
      x-kubernetes-list-type: set
      description: >-
        Directories the tool writes besides /work and /tmp (its configuration it renders, its own temporary files): each is
        an empty directory of its own for the step's run, and the rest of its file system stays read-only.
      items:
        type: string
        maxLength: 512
        # absolute, and no segment is . or ..
        pattern: '^(/(\.[-_A-Za-z0-9][-._A-Za-z0-9]*|\.\.[-._A-Za-z0-9]+|[-_A-Za-z0-9][-._A-Za-z0-9]*))+$'
        x-kubernetes-validations:
          - rule: "!['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, self == r || self.startsWith(r + '/'))"
            message: A writable path is a directory of its own, outside the step runner's directories.
    resources: {{ include "yoink.resources" . | nindent 6 }}
    failures:
      type: array
      maxItems: 32
      x-kubernetes-list-type: atomic
      description: >-
        The lines of the tool's standard error that mean a class of yoink's failure catalog, matched in order. The
        class must be one the catalog lets a procedure declare, or the procedure registers nothing (InvalidProcedure).
      items:
        type: object
        required: [class, pattern]
        properties:
          class: {{ include "yoink.failureReason" . }}
          pattern: {type: string, minLength: 1, maxLength: 512}
    bind: {type: string, minLength: 1, maxLength: 128}
    env:
      type: object
      maxProperties: 128
      additionalProperties: {type: string, maxLength: 8192}
    {{- if ne . "prepare" }}
    stdin:
      type: object
      required: [artifact]
      properties:
        artifact: {type: string, minLength: 1, maxLength: 128}
    stdout:
      type: object
      x-kubernetes-validations:
        - rule: "has(self.artifact) != has(self.discard)"
          message: Choose one output artifact or discard.
      properties:
        artifact: {type: string, minLength: 1, maxLength: 128}
        discard: {type: boolean, enum: [true]}
    {{- end }}
    {{- if eq . "prepare" }}
    outputs:
      type: object
      maxProperties: 16
      description: >-
        Key material the step writes into a file of /work, which the step's runner encrypts to the coordinator alone; the
        coordinator puts it into the Restore's own Secret, which its recovery services mount (files[].prepared) and which
        ends with the Restore's target.
      additionalProperties:
        type: object
        required: [type, file]
        properties:
          type: {type: string, enum: [secret]}
          file: {type: string, maxLength: 512, pattern: '^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$'}
    {{- end }}
    {{- if or (eq . "capture") (eq . "into") }}
    outputs:
      type: object
      maxProperties: 64
      additionalProperties:
        type: object
        required: [type, file]
        properties:
          type: {type: string, enum: [string]}
          file: {type: string, maxLength: 512, pattern: '^/work/([a-zA-Z0-9_-][a-zA-Z0-9._-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9._-]*$'}
    {{- end }}
    {{- if eq . "restore" }}
    materialize:
      type: object
      required: [artifact, destination, preserveObjectKeys]
      properties:
        artifact: {type: string, minLength: 1, maxLength: 128}
        destination:
          type: string
          maxLength: 256
          # a binding of the recovery target (target.<binding>: its private bucket), or a directory of the Restore's
          # run volume (work/<name>: each object at /work/<name>/<key>, for a later restore step)
          pattern: '^(target\.[a-zA-Z][a-zA-Z0-9_-]*|work/[a-z0-9][a-z0-9-]*)$'
        preserveObjectKeys: {type: boolean, enum: [true]}
    {{- end }}
{{- end -}}
