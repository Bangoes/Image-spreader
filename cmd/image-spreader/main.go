// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Command image-spreader makes sure every container image used by a running
// pod is cached on at least minCopies nodes, so that a P2P registry mirror
// such as Spegel can serve it from a peer after a reschedule instead of
// pulling it from the upstream registry again.
//
// One pass:
//
//  1. Inventory: images of running pods (DaemonSet and static pods excluded).
//  2. Holders: nodes that already have the image, from node.status.images
//     (capped by the kubelet, 50 entries by default), nodes running a pod
//     with that image, and OpenKruise NodeImage status.
//  3. For every image below minCopies holders, pick ONE target node (Ready,
//     schedulable, not excluded, enough disk, different zone preferred) and
//     create an OpenKruise ImagePullJob pinned to that node. kruise-daemon
//     pulls through the CRI, so through containerd's mirror configuration,
//     i.e. through Spegel when it is installed.
//  4. Throttling: at most maxPullsPerRun new pulls per pass,
//     maxInflightPerNode in-flight pulls per node and maxInflightPerZone per
//     zone (0 = no limit; defaults: unlimited, unlimited, 1).
//
// Modes (config key "mode"):
//
//   - scheduled: run one pass and exit (CronJob).
//   - continuous: watch pods, nodes and ImagePullJobs, run a pass after
//     relevant changes (debounced, rate limited) and periodically; serve
//     /metrics, /healthz and /readyz (Deployment).
//
// Configuration: JSON file named by $CONFIG_FILE (rendered by the Helm
// chart). $DRY_RUN=true|false overrides dryRun. dryRun (the default) only
// logs decisions.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"image-spreader/internal/spreader"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Println(version)
		return
	}
	os.Exit(run())
}

func run() int {
	cfg, err := spreader.LoadConfig(os.Getenv("CONFIG_FILE"), os.LookupEnv)
	if err != nil {
		spreader.Logf("ERROR invalid configuration: %v", err)
		return 1
	}
	spreader.Logf("image-spreader %s, mode %s, dryRun=%v", version, cfg.Mode, cfg.DryRun)
	kube, err := spreader.NewInClusterKube()
	if err != nil {
		spreader.Logf("ERROR %v", err)
		return 1
	}
	if cfg.Mode == "continuous" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		if err := spreader.RunContinuous(ctx, cfg, kube, kube); err != nil {
			spreader.Logf("ERROR %v", err)
			return 1
		}
		return 0
	}
	if _, err := spreader.RunOnce(cfg, kube); err != nil {
		return 1
	}
	return 0
}
