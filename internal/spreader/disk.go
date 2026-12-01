// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"encoding/json"
	"strconv"
)

// PromSample is one element of a Prometheus instant-vector result.
type PromSample struct {
	Metric map[string]string `json:"metric"`
	// [unix time, "value"]
	Value []json.RawMessage `json:"value"`
}

func (s PromSample) float() (float64, bool) {
	if len(s.Value) != 2 {
		return 0, false
	}
	var str string
	if err := json.Unmarshal(s.Value[1], &str); err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(str, 64)
	return v, err == nil
}

// NodeAliases maps each node name and every node address (IP, hostname) to
// the node name.
func NodeAliases(nodes []Node) map[string]string {
	out := map[string]string{}
	for _, n := range nodes {
		out[n.Metadata.Name] = n.Metadata.Name
	}
	for _, n := range nodes {
		for _, a := range n.Status.Addresses {
			if _, taken := out[a.Address]; a.Address != "" && !taken {
				out[a.Address] = n.Metadata.Name
			}
		}
	}
	return out
}

// DiskFromPrometheus turns raw node-exporter results, keyed by mountpoint,
// into per-node usage. For each node the first mountpoint of
// cfg.Prometheus.Mountpoints with data wins. The node is identified by the
// first label of cfg.Prometheus.NodeLabels whose value (port stripped)
// matches a node name or address.
func DiskFromPrometheus(availByMP, sizeByMP map[string][]PromSample, nodes []Node, cfg *Config) map[string]DiskUsage {
	aliases := NodeAliases(nodes)
	index := func(results []PromSample) map[string]float64 {
		out := map[string]float64{}
		for _, r := range results {
			for _, key := range cfg.Prometheus.NodeLabels {
				val, ok := r.Metric[key]
				if !ok {
					continue
				}
				if node, ok := aliases[StripPort(val)]; ok {
					if v, ok := r.float(); ok {
						out[node] = v
					}
					break
				}
			}
		}
		return out
	}
	disk := map[string]DiskUsage{}
	for _, mp := range cfg.Prometheus.Mountpoints {
		avail, size := index(availByMP[mp]), index(sizeByMP[mp])
		for node, sz := range size {
			a, ok := avail[node]
			if _, done := disk[node]; done || !ok || sz <= 0 {
				continue
			}
			disk[node] = DiskUsage{Used: sz - a, Size: sz}
		}
	}
	return disk
}

// KubeletSummary is the subset of the kubelet /stats/summary we read.
type KubeletSummary struct {
	Node struct {
		Runtime *struct {
			ImageFs *struct {
				CapacityBytes  *float64 `json:"capacityBytes"`
				AvailableBytes *float64 `json:"availableBytes"`
			} `json:"imageFs"`
		} `json:"runtime"`
	} `json:"node"`
}

// DiskFromKubeletSummary returns the image filesystem usage, if reported.
func DiskFromKubeletSummary(s *KubeletSummary) (DiskUsage, bool) {
	rt := s.Node.Runtime
	if rt == nil || rt.ImageFs == nil || rt.ImageFs.CapacityBytes == nil || *rt.ImageFs.CapacityBytes == 0 ||
		rt.ImageFs.AvailableBytes == nil {
		return DiskUsage{}, false
	}
	c, a := *rt.ImageFs.CapacityBytes, *rt.ImageFs.AvailableBytes
	return DiskUsage{Used: c - a, Size: c}, true
}
