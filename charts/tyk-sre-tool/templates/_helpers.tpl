{{- define "tool.selector" -}}
control-plane: controller-manager
app.kubernetes.io/name: tyk-sre-tool
{{- end }}

{{- define "tool.labels" -}}
app.kubernetes.io/name: tyk-sre-tool
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}
