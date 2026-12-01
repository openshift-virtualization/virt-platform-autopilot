{{- if or .Hardware.PCIDevicesPresent .Hardware.GPUPresent }}
# CodeRabbit E2E test: harmless existing non-GA MachineConfig change. DO NOT MERGE.
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: 50-virt-pci-passthrough
  labels:
    machineconfiguration.openshift.io/role: worker
spec:
  kernelArguments:
  # according to https://docs.redhat.com/en/documentation/openshift_container_platform/4.20/html/hardware_networks/configuring-sriov-device#nw-sriov-configuring-device_configuring-sriov-device
    - intel_iommu=on
    - iommu=pt
{{- end }}
