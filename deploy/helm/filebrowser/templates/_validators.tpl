{{- define "filebrowser.validators" -}}
{{- if gt (int .Values.replicaCount) 1 }}
{{- if ne .Values.config.db.driver "postgres" }}
{{- fail "replicaCount > 1 时 config.db.driver 必须为 postgres" }}
{{- end }}
{{- if and (hasKey .Values.env "FB_DB_DRIVER") (ne .Values.env.FB_DB_DRIVER "postgres") }}
{{- fail "replicaCount > 1 时 env.FB_DB_DRIVER 必须为 postgres 或移除该覆盖" }}
{{- end }}
{{- end }}
{{- end -}}
