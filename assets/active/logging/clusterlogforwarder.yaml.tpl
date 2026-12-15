{{- $auditEnabled := hasAnnotation .HCO.Object "platform.kubevirt.io/enable-audit-logging" "true" }}
{{- $auditOTLP := false }}
{{- if $auditEnabled }}
{{- $auditOTLP = crdHasEnum "clusterlogforwarders.observability.openshift.io" "spec.outputs.lokiStack.dataModel" "Otel" }}
{{- end }}
apiVersion: observability.openshift.io/v1
kind: ClusterLogForwarder
metadata:
  name: instance
  namespace: openshift-logging
{{- if $auditOTLP }}
  annotations:
    observability.openshift.io/tech-preview-otlp-output: "enabled"
{{- end }}
spec:
  serviceAccount:
    name: collector
  outputs:
    - name: default-lokistack
      type: lokiStack
      lokiStack:
        target:
          name: logging-loki
          namespace: openshift-logging
        authentication:
          token:
            from: serviceAccount
      tls:
        ca:
          key: service-ca.crt
          configMapName: openshift-service-ca.crt
    {{- if $auditOTLP }}
    - name: audit-lokistack
      type: lokiStack
      lokiStack:
        target:
          name: logging-loki
          namespace: openshift-logging
        dataModel: Otel
        authentication:
          token:
            from: serviceAccount
      tls:
        ca:
          key: service-ca.crt
          configMapName: openshift-service-ca.crt
    {{- end }}
  filters:
    - name: drop-debug-infra
      type: drop
      drop:
        - test:
            - field: .level
              matches: "debug|trace"
    - name: drop-health-probes
      type: drop
      drop:
        - test:
            - field: .message
              matches: '"GET /healthz" 200|"GET /readyz" 200|"GET /livez" 200'
    {{- if $auditEnabled }}
    - name: audit-drop-non-complete
      type: drop
      drop:
        - test:
            - field: .stage
              notMatches: ResponseComplete
    - name: audit-drop-system-users
      type: drop
      drop:
        - test:
            - field: .user.username
              matches: "^system:serviceaccount:"
        - test:
            - field: .user.username
              matches: "^system:node:"
        - test:
            - field: .user.username
              matches: "^system:(apiserver|kube-|anonymous|unauthenticated|openshift:|aggregator|monitoring|multus)"
    - name: audit-drop-noisy-verbs
      type: drop
      drop:
        - test:
            - field: .verb
              matches: "^(watch|deletecollection|proxy)$"
    {{- end }}
  pipelines:
    - name: infra-logs
      inputRefs:
        - infrastructure
      filterRefs:
        - drop-debug-infra
        - drop-health-probes
      outputRefs:
        - default-lokistack
    - name: app-logs
      inputRefs:
        - application
      filterRefs:
        - drop-health-probes
      outputRefs:
        - default-lokistack
    {{- if $auditEnabled }}
    - name: audit-logs
      inputRefs:
        - audit
      filterRefs:
        - audit-drop-non-complete
        - audit-drop-system-users
        - audit-drop-noisy-verbs
      outputRefs:
        {{- if $auditOTLP }}
        - audit-lokistack
        {{- else }}
        - default-lokistack
        {{- end }}
    {{- end }}
