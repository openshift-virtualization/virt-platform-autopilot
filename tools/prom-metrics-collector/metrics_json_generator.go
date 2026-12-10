/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.  * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright 2023 Red Hat, Inc.
 *
 */

// prom-metrics-collector generates a JSON description of all Prometheus metrics
// exposed by virt-platform-autopilot, for use with prom-metrics-linter.
//
// Usage:
//
//	go run ./tools/prom-metrics-collector/ > /tmp/metrics.json
//
// The output is compatible with the --metric-families flag of the
// quay.io/kubevirt/prom-metrics-linter container image.
package main

import (
	"encoding/json"
	"os"

	dto "github.com/prometheus/client_model/go"
)

// metricFamilies lists all Prometheus metrics exposed by virt-platform-autopilot.
// Keep this in sync with pkg/observability/metrics.go.
var metricFamilies = []*dto.MetricFamily{
	{
		Name: new("kubevirt_autopilot_render_failed"),
		Help: new("Asset rendering failures by reason and code (1=failed, 0=healthy or excluded; the series persists after recovery)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_compliance_status"),
		Help: new("Compliance status of managed resources (1=synced, 0=drifted/failed, 2=staged)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_thrashing_total"),
		Help: new("Total number of reconciliation throttling events (anti-thrashing gate hits)"),
		Type: new(dto.MetricType_COUNTER),
	},
	{
		Name: new("kubevirt_autopilot_paused_resources"),
		Help: new("Resources currently paused due to edit war detection (1=paused, 0=active)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_customization_info"),
		Help: new("Tracks intentional customizations (always 1 when present). Type: patch/ignore/unmanaged"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_missing_dependency"),
		Help: new("Indicates missing optional CRDs (1=missing, 0=present)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_dependency_opted_in"),
		Help: new("Indicates whether the feature requiring a managed CRD is enabled (1=enabled, 0=not enabled)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_reconcile_duration_seconds"),
		Help: new("Duration of asset reconciliation operations (rendering + SSA apply)"),
		Type: new(dto.MetricType_HISTOGRAM),
	},
	{
		Name: new("kubevirt_autopilot_tombstone_status"),
		Help: new("Tombstone deletion status (1=exists, 0=deleted, -1=error, -2=skipped)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_machineconfig_update_staged"),
		Help: new("MachineConfig updates staged for an active MCP rollout (1=staged)"),
		Type: new(dto.MetricType_GAUGE),
	},
	{
		Name: new("kubevirt_autopilot_machineconfig_update_staged_since_seconds"),
		Help: new("Unix time when a MachineConfig update was staged"),
		Type: new(dto.MetricType_GAUGE),
	},
}

type collectorOutput struct {
	MetricFamilies []*dto.MetricFamily `json:"metricFamilies"`
}

func main() {
	out := collectorOutput{MetricFamilies: metricFamilies}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		panic(err)
	}
}
