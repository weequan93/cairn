{{- define "cairn.agent.name" -}}
{{- printf "%s-vector" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- define "cairn.agent.role" -}}
{{- printf "cairn-%s-%s" .Release.Namespace .Release.Name -}}
{{- end -}}
{{- define "cairn.agent.labels" -}}
app.kubernetes.io/name: cairn-agent
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}
