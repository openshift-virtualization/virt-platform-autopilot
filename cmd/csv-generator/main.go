/*
Copyright 2026 The Virt Platform Autopilot Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// csv-generator outputs an OLM ClusterServiceVersion YAML for virt-platform-autopilot
// to stdout.  It is embedded at /usr/bin/csv-generator in the operator image so that
// HCO's build-manifests.sh can invoke it (via "podman/docker run --entrypoint") to
// collect the operator's contribution when building the unified HCO OLM bundle.
//
// Usage:
//
//	csv-generator \
//	  --csv-version=0.1.0 \
//	  --namespace=openshift-cnv \
//	  --operator-image=quay.io/openshift-virtualization/virt-platform-autopilot@sha256:... \
//	  --operator-version=0.1.0 \
//	  [--pull-policy=IfNotPresent] \
//	  [--additional-images=ENVKEY1:registry.redhat.io/image1,ENVKEY2:registry.redhat.io/image2] \
//	  [--dump-crds]
package main

import (
	"flag"
	"fmt"
	"maps"
	"os"

	"sigs.k8s.io/yaml"

	"github.com/kubevirt/virt-platform-autopilot/assets"
	"github.com/kubevirt/virt-platform-autopilot/cmd/csv-generator/parser"
	"github.com/kubevirt/virt-platform-autopilot/pkg/rbac"
)

// Metrics endpoint TLS wiring. These mirror the constants in pkg/metricstls and
// the metrics Service asset; kept as literals here to keep the generator's
// dependency tree small.
const (
	metricsPort           = 8443
	metricsCertVolumeName = "metrics-serving-cert"
	metricsCertMountPath  = "/etc/tls/private"
	metricsCertSecretName = "virt-platform-autopilot-metrics-tls"
)

const (
	networkPolicyLabelPrefix = "np.kubevirt.io/"
	// allowEgressToDNSAndAPIServerLabel if this label is set, the network policy will allow egress to DNS and API server
	allowEgressToDNSAndAPIServerLabel = networkPolicyLabelPrefix + "allow-access-cluster-services"
	// allowIngressToMetricsEndpointLabel if this label is set, the network policy will allow ingress to the metrics endpoint
	allowIngressToMetricsEndpointLabel = networkPolicyLabelPrefix + "allow-prometheus-access"
)

// ─── OLM ClusterServiceVersion types ─────────────────────────────────────────
// Minimal type definitions matching operators.coreos.com/v1alpha1.
// We avoid importing operator-framework/api to keep the dependency tree small.

type PolicyRule struct {
	APIGroups     []string `json:"apiGroups"`
	Resources     []string `json:"resources"`
	ResourceNames []string `json:"resourceNames,omitempty"`
	Verbs         []string `json:"verbs"`
}

type StrategyDeploymentPermissions struct {
	ServiceAccountName string       `json:"serviceAccountName"`
	Rules              []PolicyRule `json:"rules"`
}

type InstallStrategySpec struct {
	ClusterPermissions []StrategyDeploymentPermissions `json:"clusterPermissions,omitempty"`
	Permissions        []StrategyDeploymentPermissions `json:"permissions,omitempty"`
	Deployments        []StrategyDeploymentSpec        `json:"deployments"`
}

type NamedInstallStrategy struct {
	Strategy string              `json:"strategy"`
	Spec     InstallStrategySpec `json:"spec"`
}

type StrategyDeploymentSpec struct {
	Name  string            `json:"name"`
	Label map[string]string `json:"label,omitempty"`
	Spec  DeploymentSpec    `json:"spec"`
}

type DeploymentSpec struct {
	Replicas int32           `json:"replicas,omitempty"`
	Selector *LabelSelector  `json:"selector,omitempty"`
	Template PodTemplateSpec `json:"template"`
}

type LabelSelector struct {
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

type PodTemplateSpec struct {
	Metadata PodMetadata `json:"metadata"`
	Spec     PodSpec     `json:"spec"`
}

type PodMetadata struct {
	Labels map[string]string `json:"labels,omitempty"`
}

type PodSpec struct {
	Containers                    []Container         `json:"containers"`
	Volumes                       []Volume            `json:"volumes,omitempty"`
	ServiceAccountName            string              `json:"serviceAccountName,omitempty"`
	SecurityContext               *PodSecurityContext `json:"securityContext,omitempty"`
	TerminationGracePeriodSeconds *int64              `json:"terminationGracePeriodSeconds,omitempty"`
	PriorityClassName             string              `json:"priorityClassName,omitempty"`
}

type Volume struct {
	Name     string                `json:"name"`
	Secret   *SecretVolumeSource   `json:"secret,omitempty"`
	EmptyDir *EmptyDirVolumeSource `json:"emptyDir,omitempty"`
}

type EmptyDirVolumeSource struct {
	SizeLimit string `json:"sizeLimit,omitempty"`
}

type SecretVolumeSource struct {
	SecretName string `json:"secretName"`
	Optional   *bool  `json:"optional,omitempty"`
}

type VolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type SeccompProfile struct {
	Type string `json:"type"`
}

type PodSecurityContext struct {
	RunAsNonRoot   *bool           `json:"runAsNonRoot,omitempty"`
	SeccompProfile *SeccompProfile `json:"seccompProfile,omitempty"`
}

type Container struct {
	Name            string               `json:"name"`
	Image           string               `json:"image"`
	ImagePullPolicy string               `json:"imagePullPolicy,omitempty"`
	Command         []string             `json:"command,omitempty"`
	Args            []string             `json:"args,omitempty"`
	Env             []parser.EnvVar      `json:"env,omitempty"`
	Resources       ResourceRequirements `json:"resources"`
	SecurityContext *SecurityContext     `json:"securityContext,omitempty"`
	LivenessProbe   *Probe               `json:"livenessProbe,omitempty"`
	ReadinessProbe  *Probe               `json:"readinessProbe,omitempty"`
	VolumeMounts    []VolumeMount        `json:"volumeMounts,omitempty"`
}

type ResourceRequirements struct {
	Limits   map[string]string `json:"limits,omitempty"`
	Requests map[string]string `json:"requests,omitempty"`
}

type SecurityContext struct {
	AllowPrivilegeEscalation *bool           `json:"allowPrivilegeEscalation,omitempty"`
	Capabilities             *Capabilities   `json:"capabilities,omitempty"`
	ReadOnlyRootFilesystem   *bool           `json:"readOnlyRootFilesystem,omitempty"`
	RunAsNonRoot             *bool           `json:"runAsNonRoot,omitempty"`
	SeccompProfile           *SeccompProfile `json:"seccompProfile,omitempty"`
}

type Capabilities struct {
	Drop []string `json:"drop,omitempty"`
}

type Probe struct {
	HTTPGet             *HTTPGetAction `json:"httpGet,omitempty"`
	InitialDelaySeconds int            `json:"initialDelaySeconds,omitempty"`
	PeriodSeconds       int            `json:"periodSeconds,omitempty"`
}

type HTTPGetAction struct {
	Path string `json:"path"`
	Port int    `json:"port"`
}

type CRDDescription struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Kind        string `json:"kind"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

type CustomResourceDefinitions struct {
	Owned    []CRDDescription `json:"owned,omitempty"`
	Required []CRDDescription `json:"required,omitempty"`
}

type InstallMode struct {
	Type      string `json:"type"`
	Supported bool   `json:"supported"`
}

type Link struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type Maintainer struct {
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
}

type NamedEntity struct {
	Name string `json:"name"`
}

type RelatedImage struct {
	Name  string `json:"name,omitempty"`
	Image string `json:"image"`
}

type CSVSpec struct {
	DisplayName               string                    `json:"displayName"`
	Description               string                    `json:"description"`
	Keywords                  []string                  `json:"keywords,omitempty"`
	Links                     []Link                    `json:"links,omitempty"`
	Maintainers               []Maintainer              `json:"maintainers,omitempty"`
	Maturity                  string                    `json:"maturity,omitempty"`
	Provider                  NamedEntity               `json:"provider"`
	Version                   string                    `json:"version"`
	CustomResourceDefinitions CustomResourceDefinitions `json:"customresourcedefinitions"`
	InstallModes              []InstallMode             `json:"installModes"`
	Install                   NamedInstallStrategy      `json:"install"`
	RelatedImages             []RelatedImage            `json:"relatedImages,omitempty"`
}

type CSVMetadata struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ClusterServiceVersion struct {
	APIVersion string      `json:"apiVersion"`
	Kind       string      `json:"kind"`
	Metadata   CSVMetadata `json:"metadata"`
	Spec       CSVSpec     `json:"spec"`
}

// ─── Main ─────────────────────────────────────────────────────────────────────

func main() {
	flag.Parse()

	if config.csvVersion == "" {
		fmt.Fprintln(os.Stderr, "error: --csv-version is required")
		flag.Usage()
		os.Exit(1)
	}
	if config.operatorVersion == "" {
		config.operatorVersion = config.csvVersion
	}

	// Derive RBAC rules from the embedded assets FS.
	// This guarantees the CSV always reflects the actual managed resources.
	rules, err := rbac.AllRules(assets.EmbeddedFS)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error generating RBAC rules: %v\n", err)
		os.Exit(1)
	}

	// Parse additional images from comma-separated ENVKEY:image pairs.
	imageEnvVars := parser.ParseAdditionalImages(config.additionalImages)

	csv := buildCSV(config, imageEnvVars, rules)

	data, err := yaml.Marshal(csv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error marshalling CSV: %v\n", err)
		os.Exit(1)
	}

	fmt.Print(string(data))
}

// buildCSV constructs the ClusterServiceVersion for virt-platform-autopilot.
func buildCSV(config configuration, additionalImageEnvVars []parser.EnvVar, rules []rbac.Rule) ClusterServiceVersion {
	falseVal := false
	trueVal := true
	gracePeriod := int64(30)

	labels := map[string]string{
		"app":           "virt-platform-autopilot",
		"control-plane": "controller-manager",
	}

	podLabels := maps.Clone(labels)
	if config.dumpNetworkPolicies {
		podLabels[allowEgressToDNSAndAPIServerLabel] = "true"
		podLabels[allowIngressToMetricsEndpointLabel] = "true"
	}

	permissions := buildPermissions(rules)
	// Publication of the inspection ConfigMaps is granted in the operator
	// namespace only. Without this the OLM install path would leave the service
	// account able to create them but not read them back.
	namespacedPermissions := buildPermissions(rbac.NamespacedRules())

	// Build relatedImages list: operator image + all additional images.
	relatedImages := buildRelatedImages(config.operatorImage, additionalImageEnvVars)

	return ClusterServiceVersion{
		APIVersion: "operators.coreos.com/v1alpha1",
		Kind:       "ClusterServiceVersion",
		Metadata: CSVMetadata{
			Name:      fmt.Sprintf("virt-platform-autopilot.v%s", config.csvVersion),
			Namespace: config.namespace,
			Annotations: map[string]string{
				"capabilities":   "Basic Install",
				"categories":     "Virtualization",
				"description":    "Automatically configures OpenShift platform settings for optimal KubeVirt/OpenShift Virtualization performance.",
				"repository":     "https://github.com/openshift-virtualization/virt-platform-autopilot",
				"containerImage": config.operatorImage,
				// alm-examples is required by HCO's CSV ingestion pipeline.
				// virt-platform-autopilot owns no CRDs, so the list is empty.
				"alm-examples": "[]",
			},
		},
		Spec: CSVSpec{
			DisplayName: "KubeVirt Platform Autopilot",
			Description: `KubeVirt Platform Autopilot automatically configures OpenShift platform settings
for optimal KubeVirt/OpenShift Virtualization performance.

It watches the HyperConverged custom resource and applies platform-level configuration
such as KubeletConfig, MachineConfig, KubeDescheduler settings, and Prometheus alert
rules based on the cluster's hardware capabilities and the desired virtualization profile.

The operator has zero API surface: it introduces no new CRDs and is fully controlled
through the existing HyperConverged resource.`,
			Keywords: []string{"kubevirt", "virtualization", "platform", "performance", "openshift"},
			Maturity: "stable",
			Version:  config.operatorVersion,
			Provider: NamedEntity{Name: "Red Hat"},
			Links: []Link{
				{Name: "Source Code", URL: "https://github.com/openshift-virtualization/virt-platform-autopilot"},
			},
			Maintainers: []Maintainer{
				{Name: "KubeVirt Team", Email: "kubevirt-dev@redhat.com"},
			},
			// virt-platform-autopilot owns no CRDs (zero API surface by design).
			// It requires the HyperConverged CRD, which is owned by HCO itself.
			CustomResourceDefinitions: CustomResourceDefinitions{
				Required: []CRDDescription{
					{
						Name:        "hyperconvergeds.hco.kubevirt.io",
						Version:     "v1",
						Kind:        "HyperConverged",
						DisplayName: "HyperConverged",
						Description: "HyperConverged is the configuration API for the KubeVirt ecosystem.",
					},
				},
			},
			InstallModes: []InstallMode{
				{Type: "OwnNamespace", Supported: true},
				{Type: "SingleNamespace", Supported: false},
				{Type: "MultiNamespace", Supported: false},
				{Type: "AllNamespaces", Supported: false},
			},
			Install: NamedInstallStrategy{
				Strategy: "deployment",
				Spec: InstallStrategySpec{
					ClusterPermissions: permissions,
					Permissions:        namespacedPermissions,
					Deployments: []StrategyDeploymentSpec{
						{
							Name:  "virt-platform-autopilot",
							Label: labels,
							Spec: DeploymentSpec{
								Replicas: 1,
								Selector: &LabelSelector{MatchLabels: labels},
								Template: PodTemplateSpec{
									Metadata: PodMetadata{Labels: podLabels},
									Spec: PodSpec{
										ServiceAccountName:            "virt-platform-autopilot",
										TerminationGracePeriodSeconds: &gracePeriod,
										PriorityClassName:             "system-cluster-critical",
										SecurityContext: &PodSecurityContext{
											RunAsNonRoot:   &trueVal,
											SeccompProfile: &SeccompProfile{Type: "RuntimeDefault"},
										},
										Containers: []Container{
											{
												Name:            "manager",
												Image:           config.operatorImage,
												ImagePullPolicy: config.pullPolicy,
												Command:         []string{"/manager"},
												Args: []string{
													"--leader-elect",
													fmt.Sprintf("--namespace=%s", config.namespace),
													fmt.Sprintf("--metrics-bind-address=:%d", metricsPort),
												},
												Env: additionalImageEnvVars,
												SecurityContext: &SecurityContext{
													AllowPrivilegeEscalation: &falseVal,
													Capabilities:             &Capabilities{Drop: []string{"ALL"}},
													ReadOnlyRootFilesystem:   &trueVal,
													RunAsNonRoot:             &trueVal,
													SeccompProfile:           &SeccompProfile{Type: "RuntimeDefault"},
												},
												Resources: ResourceRequirements{
													Requests: map[string]string{"cpu": "100m", "memory": "128Mi"},
												},
												LivenessProbe: &Probe{
													HTTPGet:             &HTTPGetAction{Path: "/healthz", Port: 8082},
													InitialDelaySeconds: 15,
													PeriodSeconds:       20,
												},
												ReadinessProbe: &Probe{
													HTTPGet:             &HTTPGetAction{Path: "/readyz", Port: 8082},
													InitialDelaySeconds: 5,
													PeriodSeconds:       10,
												},
												VolumeMounts: []VolumeMount{
													{
														Name:      metricsCertVolumeName,
														MountPath: metricsCertMountPath,
														ReadOnly:  true,
													},
													{
														Name:      "tmp",
														MountPath: "/tmp",
													},
												},
											},
										},
										// The service-ca serving-cert secret is created by the
										// OpenShift service-ca operator after the metrics Service is
										// reconciled; optional lets the pod start before it exists.
										Volumes: []Volume{
											{
												Name: metricsCertVolumeName,
												Secret: &SecretVolumeSource{
													SecretName: metricsCertSecretName,
													Optional:   &trueVal,
												},
											},
											{
												Name:     "tmp",
												EmptyDir: &EmptyDirVolumeSource{SizeLimit: "64Mi"},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			RelatedImages: relatedImages,
		},
	}
}

// buildPermissions converts pkg/rbac Rules to OLM PolicyRules under the
// virt-platform-autopilot service account. OLM turns clusterPermissions into
// a ClusterRole and permissions into a namespaced Role, from the same shape.
func buildPermissions(rules []rbac.Rule) []StrategyDeploymentPermissions {
	policyRules := make([]PolicyRule, 0, len(rules))
	for _, r := range rules {
		pr := PolicyRule{
			APIGroups: r.APIGroups,
			Resources: r.Resources,
			Verbs:     r.Verbs,
		}
		if len(r.ResourceNames) > 0 {
			pr.ResourceNames = r.ResourceNames
		}
		policyRules = append(policyRules, pr)
	}
	return []StrategyDeploymentPermissions{
		{
			ServiceAccountName: "virt-platform-autopilot",
			Rules:              policyRules,
		},
	}
}

// buildRelatedImages constructs the relatedImages list from the operator image
// and any additional images passed via --additional-images.
func buildRelatedImages(operatorImage string, additionalImageEnvVars []parser.EnvVar) []RelatedImage {
	relatedImages := []RelatedImage{
		{
			Name:  operatorImage,
			Image: operatorImage,
		},
	}

	// Add all additional images to relatedImages.
	for _, envVar := range additionalImageEnvVars {
		relatedImages = append(relatedImages, RelatedImage{
			Name:  envVar.Value,
			Image: envVar.Value,
		})
	}

	return relatedImages
}
