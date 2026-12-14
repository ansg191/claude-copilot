{{/* The name of most resources: the release name, plus "-claude-copilot" unless it already says so. */}}
{{- define "claude-copilot.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* Labels that pick claude-copilot's pods. */}}
{{- define "claude-copilot.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Labels for every resource. */}}
{{- define "claude-copilot.labels" -}}
{{ include "claude-copilot.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{/* The namespace sandbox pods run in. */}}
{{- define "claude-copilot.sandboxNamespace" -}}
{{- .Values.sandbox.namespace | default (printf "%s-sandboxes" .Release.Namespace) -}}
{{- end -}}

{{/* The Secret with the secrets in `secrets`, or the one the user made. */}}
{{- define "claude-copilot.secretName" -}}
{{- .Values.existingSecret | default (include "claude-copilot.fullname" .) -}}
{{- end -}}

{{/* The CloudNativePG Cluster, with cnpg.enabled. */}}
{{- define "claude-copilot.cnpgClusterName" -}}
{{- printf "%s-postgres" (include "claude-copilot.fullname" .) -}}
{{- end -}}

{{/* The Secret that holds the sandboxd token. */}}
{{- define "claude-copilot.sandboxdSecretName" -}}
{{- printf "%s-sandboxd" (include "claude-copilot.fullname" .) -}}
{{- end -}}

{{/*
The sandboxd token: sandbox.sandboxdToken if set, else the one in the
cluster from the last install or upgrade, else a new random one. Several
templates need it, so the first one to ask stores it in .Values, and the
rest get the same token.
*/}}
{{- define "claude-copilot.sandboxdToken" -}}
{{- if not (hasKey .Values.sandbox "generatedToken") -}}
{{- $token := .Values.sandbox.sandboxdToken -}}
{{- if not $token -}}
{{- $existing := lookup "v1" "Secret" .Release.Namespace (include "claude-copilot.sandboxdSecretName" .) -}}
{{- if $existing -}}
{{- $token = index $existing.data "token" | b64dec -}}
{{- else -}}
{{- $token = randAlphaNum 43 -}}
{{- end -}}
{{- end -}}
{{- $_ := set .Values.sandbox "generatedToken" $token -}}
{{- end -}}
{{- .Values.sandbox.generatedToken -}}
{{- end -}}
