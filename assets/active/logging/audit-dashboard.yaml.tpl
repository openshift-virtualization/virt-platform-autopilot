apiVersion: perses.dev/v1alpha2
kind: PersesDashboard
metadata:
  name: ocp-audit-log-viewer
  namespace: {{ .HCO.GetNamespace | default "openshift-cnv" }}
spec:
{{- $upstream := readAsset "logging/ocp-audit-log-viewer.upstream.yaml" | fromYaml }}
{{ dig "spec" (dict) $upstream | toYaml | replace "name: loki-datasource" "name: loki-audit" | indent 2 }}
