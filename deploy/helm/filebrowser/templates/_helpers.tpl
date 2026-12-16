{{- define "filebrowser.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filebrowser.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "filebrowser.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "filebrowser.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "filebrowser.selectorLabels" -}}
app.kubernetes.io/name: {{ include "filebrowser.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "filebrowser.labels" -}}
helm.sh/chart: {{ include "filebrowser.chart" . }}
{{ include "filebrowser.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "filebrowser.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "filebrowser.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "filebrowser.secretName" -}}
{{- default (printf "%s-secrets" (include "filebrowser.fullname" .)) .Values.secrets.existingSecret -}}
{{- end -}}

{{- define "filebrowser.claimName" -}}
{{- $root := index . 0 -}}
{{- $name := index . 1 -}}
{{- $p := index $root.Values.persistence $name -}}
{{- if eq $p.type "existingClaim" -}}
{{- required (printf "persistence.%s.existingClaim 必填" $name) $p.existingClaim -}}
{{- else -}}
{{- printf "%s-%s" (include "filebrowser.fullname" $root) $name -}}
{{- end -}}
{{- end -}}

{{- define "filebrowser.volumeName" -}}
{{- $root := index . 0 -}}
{{- $name := index . 1 -}}
{{- printf "%s-%s-%s-pv" $root.Release.Namespace (include "filebrowser.fullname" $root) $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
