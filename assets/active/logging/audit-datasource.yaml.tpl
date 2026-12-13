apiVersion: perses.dev/v1alpha2
kind: PersesDatasource
metadata:
  name: loki-audit
  namespace: {{ .HCO.GetNamespace | default "openshift-cnv" }}
spec:
  config:
    default: false
    display:
      name: OpenShift Audit Logs
    plugin:
      kind: LokiDatasource
      spec:
        proxy:
          kind: HTTPProxy
          spec:
            url: https://logging-loki-gateway-http.openshift-logging.svc.cluster.local:8080/api/logs/v1/audit
            headers:
              X-Scope-OrgID: audit
            secret: loki-audit-secret
  client:
    tls:
      enable: true
      caCert:
        type: file
        certPath: /ca/service-ca.crt
