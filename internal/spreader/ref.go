// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import "strings"

// Normalize returns the fully qualified registry/repo[:tag] form used by
// containerd (digest dropped). "nginx:1.2" -> "docker.io/library/nginx:1.2".
func Normalize(ref string) string {
	name, _, _ := strings.Cut(ref, "@")
	parts := strings.Split(name, "/")
	if len(parts) == 1 {
		return "docker.io/library/" + name
	}
	first := parts[0]
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		name = "docker.io/" + name
		parts = strings.Split(name, "/")
	}
	switch parts[0] {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		rest := parts[1:]
		if len(rest) == 1 {
			rest = append([]string{"library"}, rest...)
		}
		name = "docker.io/" + strings.Join(rest, "/")
	}
	return name
}

// TagOf returns the tag of an image reference and whether it has one.
// Registry ports are not mistaken for tags ("reg:5000/app" -> no tag).
func TagOf(ref string) (string, bool) {
	name, _, _ := strings.Cut(ref, "@")
	last := name[strings.LastIndex(name, "/")+1:]
	_, tag, ok := strings.Cut(last, ":")
	return tag, ok
}

func HasDigest(ref string) bool { return strings.Contains(ref, "@") }

// StripPort: "10.0.0.1:9100" -> "10.0.0.1"; "[fd00::1]:9100" -> "fd00::1";
// "ip-10-0-0-1.ec2.internal" unchanged.
func StripPort(value string) string {
	if strings.HasPrefix(value, "[") {
		inner, _, _ := strings.Cut(value[1:], "]")
		return inner
	}
	if strings.Count(value, ":") == 1 {
		host, _, _ := strings.Cut(value, ":")
		return host
	}
	return value
}
