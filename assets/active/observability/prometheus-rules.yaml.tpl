apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
# CodeRabbit E2E initial GA change; removed by a follow-up commit. DO NOT MERGE.
metadata:
  name: virt-platform-autopilot-alerts
  namespace: {{ .HCO.GetNamespace | default "openshift-cnv" }}
  labels:
    app: virt-platform-autopilot
    prometheus: k8s
    role: alert-rules
spec:
  groups:
    - name: virt-platform-autopilot.critical
      interval: 30s
      rules:
        - alert: VirtPlatformAutopilotSyncFailed
          # Core health indicator: Asset failed to apply for >15min
          # Expr: kubevirt_autopilot_compliance_status == 0 (for > 15m)
          # 15m allows for transient API errors or slow rollouts (like MachineConfig)
          # If it persists longer, the automation is broken and requires attention
          # Matching == 0 (not != 1) deliberately excludes 2 = Staged: a MachineConfig
          # update held for an MCP rollout is out of sync by design, not by failure.
          # See docs/machineconfig-rollout-coalescing.md
          expr: |
            kubevirt_autopilot_compliance_status == 0
          for: 15m
          labels:
            severity: critical
            operator: virt-platform-autopilot
            kubernetes_operator_part_of: kubevirt
            kubernetes_operator_component: autopilot
            operator_health_impact: critical
          annotations:
            summary: "virt-platform-autopilot failed to sync {{`{{ $labels.kind }}/{{ $labels.name }}`}}"
            description: |-
              virt-platform-autopilot has failed to apply the Golden State
              to {{`{{ $labels.kind }}/{{ $labels.name }}`}} in namespace {{`{{ $labels.namespace }}`}}
              for 15 minutes.

              This indicates the automation is broken and requires immediate attention.

              Current compliance status: {{`{{ $value }}`}}
              (0 = Drifted/Sync Failed, 1 = Synced, 2 = Staged for an MCP rollout)
            runbook_url: "{{ printf (.RunbookURLTemplate | default "https://kubevirt.io/monitoring/runbooks/%s") "VirtPlatformAutopilotSyncFailed" }}"

    - name: virt-platform-autopilot.warning
      interval: 30s
      rules:
        - alert: VirtPlatformAutopilotThrashingDetected
          # Edit war indicator: Another controller or user is fighting our configuration
          # Expr: kubevirt_autopilot_paused_resources > 0
          # Any resource currently paused indicates an active conflict
          # The operator has paused automation to protect the API server
          # This metric is set to 1 when pause annotation is added, 0 when removed
          expr: |
            kubevirt_autopilot_paused_resources > 0
          labels:
            severity: warning
            operator: virt-platform-autopilot
            kubernetes_operator_part_of: kubevirt
            kubernetes_operator_component: autopilot
            operator_health_impact: warning
          annotations:
            summary: "Edit war detected on {{`{{ $labels.kind }}/{{ $labels.name }}`}}"
            description: |-
              virt-platform-autopilot detected an "Edit War" on
              {{`{{ $labels.kind }}/{{ $labels.name }}`}} in namespace {{`{{ $labels.namespace }}`}}.

              Automation has been paused to protect the API server from thrashing.

              Paused status: {{`{{ $value }}`}} (1=paused, 0=active)

              This indicates another controller or user is modifying the resource,
              conflicting with the autopilot's desired state.

              To resume reconciliation, remove the annotation:
              platform.kubevirt.io/reconcile-paused="true"
            runbook_url: "{{ printf (.RunbookURLTemplate | default "https://kubevirt.io/monitoring/runbooks/%s") "VirtPlatformAutopilotThrashingDetected" }}"

        - alert: VirtPlatformAutopilotDependencyMissing
          # Soft dependency indicator: Optional CRD is missing for an enabled feature
          # Both metrics are emitted together for the same GVK set, so the join
          # cannot see one without the other. Opt-in state is a value rather than
          # a label because it toggles at runtime.
          # Related platform features will not be configured until CRD is installed
          # This is a warning, not critical - cluster is functional but feature-incomplete
          expr: |
            kubevirt_autopilot_missing_dependency == 1
              and on(group, version, kind)
                kubevirt_autopilot_dependency_opted_in == 1
          for: 5m
          labels:
            severity: warning
            operator: virt-platform-autopilot
            kubernetes_operator_part_of: kubevirt
            kubernetes_operator_component: autopilot
            operator_health_impact: none
          annotations:
            summary: "Missing optional CRD: {{`{{ $labels.kind }}.{{ $labels.version }}.{{ $labels.group }}`}}"
            description: |-
              virt-platform-autopilot detected that the optional CRD
              {{`{{ $labels.kind }}.{{ $labels.version }}.{{ $labels.group }}`}} is missing
              from the cluster.

              Related platform features (e.g., LoadAware Scheduling, Node Health Checks)
              will not be configured until this CRD is installed.

              If the related operator is not installed intentionally, you can silence
              this alert or opt-out via platform.kubevirt.io/mode: unmanaged annotation.
            runbook_url: "{{ printf (.RunbookURLTemplate | default "https://kubevirt.io/monitoring/runbooks/%s") "VirtPlatformAutopilotDependencyMissing" }}"

        - alert: VirtPlatformAutopilotLoggingStorageNotConfigured
          expr: |
            kubevirt_autopilot_render_failed{asset="logging-lokistack", reason="configuration", code="NoDefaultStorageClass"} == 1
          for: 15m
          labels:
            severity: warning
            # Route and filter this alert with the affected LokiStack namespace,
            # not the operator namespace: the problem and its remediation belong
            # to logging storage, and the LokiStack asset targets openshift-logging.
            namespace: openshift-logging
            operator: virt-platform-autopilot
            kubernetes_operator_part_of: kubevirt
            kubernetes_operator_component: autopilot
            operator_health_impact: warning
          annotations:
            summary: "Autopilot logging storage is not configured for {{`{{ $labels.asset }}`}}"
            description: |-
              virt-platform-autopilot cannot configure Loki block storage for {{`{{ $labels.asset }}`}}:
              no explicit storage class, existing LokiStack storage class,
              or cluster default StorageClass is available.

              Set platform.kubevirt.io/logging-storage-class on HyperConverged
              to a suitable StorageClass, or configure a cluster default.
              Inspect RenderFailed events on HyperConverged for details.
            runbook_url: "{{ printf (.RunbookURLTemplate | default "https://kubevirt.io/monitoring/runbooks/%s") "VirtPlatformAutopilotLoggingStorageNotConfigured" }}"

        - alert: VirtPlatformAutopilotTombstoneStuck
          # Tombstone cleanup indicator: Tombstone deletion failed or skipped
          # Expr: kubevirt_autopilot_tombstone_status < 0
          # -1 = deletion error, -2 = label mismatch (not managed by autopilot)
          # Manual intervention may be required to remove the resource
          expr: |
            kubevirt_autopilot_tombstone_status < 0
          for: 30m
          labels:
            severity: warning
            operator: virt-platform-autopilot
            kubernetes_operator_part_of: kubevirt
            kubernetes_operator_component: autopilot
            operator_health_impact: warning
          annotations:
            summary: "Tombstone deletion stuck for {{`{{ $labels.kind }}/{{ $labels.name }}`}}"
            description: |-
              virt-platform-autopilot cannot delete tombstoned resource
              {{`{{ $labels.kind }}/{{ $labels.name }}`}} in namespace {{`{{ $labels.namespace }}`}}.

              Status: {{`{{ $value }}`}}
              (-1 = deletion error, -2 = label mismatch)

              Label mismatch: Resource exists but lacks the required management label
              (platform.kubevirt.io/managed-by=virt-platform-autopilot).
              This is a safety check to prevent deleting user-created resources.

              Deletion error: Resource deletion failed (check finalizers, webhooks, or RBAC).

              Manual intervention may be required to remove this resource.
            runbook_url: "{{ printf (.RunbookURLTemplate | default "https://kubevirt.io/monitoring/runbooks/%s") "VirtPlatformAutopilotTombstoneStuck" }}"

    - name: virt-platform-autopilot.info
      interval: 30s
      rules:
        - alert: VirtPlatformAutopilotMachineConfigUpdateStaged
          # Informational only: a staged update is intentional and will be
          # applied when a matching MCP reports Updating=True, which may
          # occur after the rollout is already underway.
          expr: |
            kubevirt_autopilot_machineconfig_update_staged == 1
          for: 5m
          labels:
            severity: info
            operator: virt-platform-autopilot
            kubernetes_operator_part_of: kubevirt
            kubernetes_operator_component: autopilot
            operator_health_impact: none
          annotations:
            summary: "MachineConfig update staged for MCP {{`{{ $labels.pool }}`}}"
            description: |-
              virt-platform-autopilot has staged an update to MachineConfig
              {{`{{ $labels.machineconfig }}`}} for MachineConfigPool {{`{{ $labels.pool }}`}}.

              The update is intentional and will be applied when a matching
              MachineConfigPool reports Updating=True, which may occur after
              the rollout is already underway. No administrator action is
              required.
            runbook_url: "{{ printf (.RunbookURLTemplate | default "https://kubevirt.io/monitoring/runbooks/%s") "VirtPlatformAutopilotMachineConfigUpdateStaged" }}"
