// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

// Minimal subsets of the Kubernetes and OpenKruise objects the spreader
// reads. Unknown fields are ignored by encoding/json.

type ObjectMeta struct {
	Name              string            `json:"name"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Namespace         string            `json:"namespace,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	CreationTimestamp string            `json:"creationTimestamp,omitempty"`
	OwnerReferences   []OwnerReference  `json:"ownerReferences,omitempty"`
}

type OwnerReference struct {
	Kind string `json:"kind"`
}

type Node struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     NodeSpec   `json:"spec"`
	Status   NodeStatus `json:"status"`
}

type NodeSpec struct {
	Unschedulable bool    `json:"unschedulable"`
	Taints        []Taint `json:"taints"`
}

type Taint struct {
	Key    string `json:"key"`
	Effect string `json:"effect,omitempty"`
}

type NodeStatus struct {
	Conditions []NodeCondition  `json:"conditions"`
	Addresses  []NodeAddress    `json:"addresses"`
	Images     []ContainerImage `json:"images"`
}

type NodeCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type NodeAddress struct {
	Type    string `json:"type"`
	Address string `json:"address"`
}

type ContainerImage struct {
	Names     []string `json:"names"`
	SizeBytes int64    `json:"sizeBytes"`
}

type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     PodSpec    `json:"spec"`
	Status   PodStatus  `json:"status"`
}

type PodStatus struct {
	Conditions []NodeCondition `json:"conditions"` // same {type, status} shape
}

type PodSpec struct {
	NodeName         string                 `json:"nodeName"`
	Containers       []Container            `json:"containers"`
	InitContainers   []Container            `json:"initContainers"`
	ImagePullSecrets []LocalObjectReference `json:"imagePullSecrets"`
}

type Container struct {
	Image string `json:"image"`
}

type LocalObjectReference struct {
	Name string `json:"name"`
}

type NodeImage struct {
	Metadata ObjectMeta      `json:"metadata"`
	Status   NodeImageStatus `json:"status"`
}

type NodeImageStatus struct {
	ImageStatuses map[string]ImageStatus `json:"imageStatuses"`
}

type ImageStatus struct {
	Tags []ImageTagStatus `json:"tags"`
}

type ImageTagStatus struct {
	Tag   string `json:"tag"`
	Phase string `json:"phase"`
}

// ImagePullJob as read back from the API (only what the spreader uses).
type ImagePullJob struct {
	Metadata ObjectMeta         `json:"metadata"`
	Spec     ImagePullJobSpec   `json:"spec"`
	Status   ImagePullJobStatus `json:"status"`
}

type ImagePullJobSpec struct {
	Image    string       `json:"image"`
	Selector NodeSelector `json:"selector"`
}

type NodeSelector struct {
	Names []string `json:"names,omitempty"`
}

type ImagePullJobStatus struct {
	CompletionTime string `json:"completionTime,omitempty"`
}
