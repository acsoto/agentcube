/*
Copyright The Volcano Authors.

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

package main

import (
	"context"
	"flag"
	"net"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/sandboxmanager"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(runtimev1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		nodeName             string
		staticPodDir         string
		placeholderNamespace string
		placeholderPodName   string
		placeholderImage     string
		placeholderRuntime   string
		heartbeatInterval    time.Duration
		metricsAddr          string
		probeAddr            string
		apiBindAddr          string
		containerdSocket     string
		containerdNamespace  string
		kataRuntime          string
		kataRuntimeConfig    string
		danConfDir           string
		netStateFile         string
		cgroupParent         string
		defaultSandboxImage  string
		healthCheckPort      int
		healthCheckTimeout   time.Duration
	)

	flag.StringVar(&nodeName, "node-name", os.Getenv("NODE_NAME"), "Name of the physical Kubernetes Node this sandbox-manager runs on (defaults to NODE_NAME env).")
	flag.StringVar(&staticPodDir, "static-pod-dir", sandboxmanager.DefaultStaticPodDir, "Directory watched by kubelet for static Pod manifests.")
	flag.StringVar(&placeholderNamespace, "placeholder-namespace", sandboxmanager.DefaultPlaceholderNamespace, "Namespace for the placeholder static Pod.")
	flag.StringVar(&placeholderPodName, "placeholder-pod-name", sandboxmanager.DefaultPlaceholderPodName, "Base name for the placeholder static Pod.")
	flag.StringVar(&placeholderImage, "placeholder-image", sandboxmanager.DefaultPlaceholderImage, "Container image for the placeholder Pod.")
	flag.StringVar(&placeholderRuntime, "placeholder-runtime-class", "", "Optional RuntimeClassName for the placeholder Pod.")
	flag.DurationVar(&heartbeatInterval, "heartbeat-interval", sandboxmanager.DefaultHeartbeatInterval, "Interval for refreshing SandboxNode.status.lastReportedAt.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", net.JoinHostPort(os.Getenv("POD_IP"), "9090"), "The address the metrics endpoint binds to (defaults to POD_IP:9090 if POD_IP is set; set to \"0\" to disable).")
	flag.StringVar(&probeAddr, "health-probe-bind-address", net.JoinHostPort(os.Getenv("POD_IP"), "8080"), "The address the probe endpoint binds to (defaults to POD_IP:8080 if POD_IP is set).")
	flag.StringVar(&apiBindAddr, "api-bind-address", sandboxmanager.DefaultAPIBindAddress, "The address the sandbox-manager HTTP API binds to.")
	flag.StringVar(&containerdSocket, "containerd-socket", sandboxmanager.DefaultContainerdSocket, "Path to the host containerd socket for launching MicroVM sandboxes.")
	flag.StringVar(&containerdNamespace, "containerd-namespace", sandboxmanager.DefaultContainerdNamespace, "Containerd namespace for AgentCube sandboxes.")
	flag.StringVar(&kataRuntime, "kata-runtime", sandboxmanager.DefaultKataRuntime, "Containerd shim v2 runtime name for Kata Containers.")
	flag.StringVar(&kataRuntimeConfig, "kata-runtime-config", sandboxmanager.DefaultKataRuntimeConfig, "Path to the Kata Containers configuration TOML file.")
	flag.StringVar(&danConfDir, "dan-conf-dir", sandboxmanager.DefaultDANConfDir, "Directory for Kata DAN host-tap JSON files.")
	flag.StringVar(&netStateFile, "net-state-file", sandboxmanager.DefaultNetStateFile, "Path to the TAP network pool state JSON file.")
	flag.StringVar(&cgroupParent, "cgroup-parent", sandboxmanager.DefaultCgroupParent, "Parent cgroup slice for sandboxes.")
	flag.StringVar(&defaultSandboxImage, "default-sandbox-image", sandboxmanager.DefaultSandboxImage, "Default container image for CreateSandbox requests.")
	flag.IntVar(&healthCheckPort, "health-check-port", sandboxmanager.DefaultHealthCheckPort, "Port inside the sandbox MicroVM to probe for readiness.")
	flag.DurationVar(&healthCheckTimeout, "health-check-timeout", sandboxmanager.DefaultHealthCheckTimeout, "Timeout waiting for sandbox health check readiness.")

	klog.InitFlags(nil)
	flag.Parse()

	if nodeName == "" {
		klog.Error("node-name must be specified via --node-name or NODE_NAME environment variable")
		os.Exit(1)
	}

	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         false,
	})
	if err != nil {
		klog.Errorf("unable to start manager: %v", err)
		os.Exit(1)
	}

	netStateStore := sandboxmanager.NewNetStateStore(netStateFile)

	reconciler := &sandboxmanager.Reconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		NodeName: nodeName,
		Placeholder: sandboxmanager.PlaceholderConfig{
			StaticPodDir:     staticPodDir,
			Namespace:        placeholderNamespace,
			PodName:          placeholderPodName,
			Image:            placeholderImage,
			RuntimeClassName: placeholderRuntime,
		},
		HeartbeatInterval:  heartbeatInterval,
		CommittedProvider:  netStateStore,
		AllocatableUpdater: netStateStore,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		klog.Errorf("unable to setup sandbox-manager reconciler: %v", err)
		os.Exit(1)
	}

	launcher := sandboxmanager.NewContainerdRuntime(sandboxmanager.RuntimeConfig{
		SocketPath:         containerdSocket,
		Namespace:          containerdNamespace,
		RuntimeName:        kataRuntime,
		RuntimeConfigPath:  kataRuntimeConfig,
		DANConfDir:         danConfDir,
		CgroupParent:       cgroupParent,
		DefaultImage:       defaultSandboxImage,
		DefaultHealthPort:  healthCheckPort,
		HealthCheckTimeout: healthCheckTimeout,
	}, netStateStore)

	syncCtx, syncCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := launcher.SyncLedger(syncCtx); err != nil {
		klog.Warningf("Unable to restore sandbox resource ledger from containerd on startup: %v", err)
	}
	syncCancel()

	apiServer := sandboxmanager.NewAPIServer(apiBindAddr, launcher)
	if err := mgr.Add(apiServer); err != nil {
		klog.Errorf("unable to add sandbox-manager API server: %v", err)
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		klog.Errorf("unable to set up health check: %v", err)
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		klog.Errorf("unable to set up ready check: %v", err)
		os.Exit(1)
	}

	klog.Infof("Starting sandbox-manager on node %s...", nodeName)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		klog.Errorf("sandbox-manager exited with error: %v", err)
		os.Exit(1)
	}
}
