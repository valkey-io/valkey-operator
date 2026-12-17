/*
Copyright 2025 Valkey Contributors.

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
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strings"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"go.uber.org/zap/zapcore"
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	vclient "github.com/valkey-io/valkey-go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	valkeyiov1beta1 "github.com/valkey-io/valkey-operator/api/v1beta1"
	"github.com/valkey-io/valkey-operator/internal/controller"
	"github.com/valkey-io/valkey-operator/internal/valkey"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

// roleEventBufferSize matches the default buffer of source.Channel, so a burst
// of role changes is absorbed rather than dropped by the poller.
const roleEventBufferSize = 1024

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(valkeyiov1alpha1.AddToScheme(scheme))
	utilruntime.Must(valkeyiov1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var pprofAddr string
	var tlsOpts []func(*tls.Config)
	var watchNamespaces []string
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "",
		"The address the pprof endpoint binds to, for example localhost:8082. Disabled by default. "+
			"The endpoint serves plain HTTP with no authentication and exposes heap contents, so "+
			"bind it to localhost and do not add it to a Service.")
	imageFlags(flag.CommandLine)
	podAnnotationFlags(flag.CommandLine)
	seenNamespaces := make(map[string]struct{})
	flag.Func("watch-namespace", "Namespace to watch (repeatable; omit for cluster-wide)", func(s string) error {
		if s == "" {
			return fmt.Errorf("watch-namespace value must not be empty")
		}
		if errs := validation.IsDNS1123Label(s); len(errs) > 0 {
			return fmt.Errorf("watch-namespace %q is not a valid namespace name: %s", s, strings.Join(errs, "; "))
		}
		if _, dup := seenNamespaces[s]; dup {
			return fmt.Errorf("watch-namespace %q specified more than once", s)
		}
		seenNamespaces[s] = struct{}{}
		watchNamespaces = append(watchNamespaces, s)
		return nil
	})
	opts := loggerOptions(flag.CommandLine)
	flag.Parse()

	if err := validateDefaultImages(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(opts)))

	metrics.Registry.MustRegister(versioncollector.NewCollector("valkey_operator"))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	// Only cache Kubernetes resources managed by this operator to reduce memory
	// usage in large clusters. User-provided Secrets (passwords, TLS certs) are
	// fetched directly from the API server via APIReader.
	managedBySelector := labels.SelectorFromSet(labels.Set{
		"app.kubernetes.io/managed-by": "valkey-operator",
	})
	cacheOpts := cache.Options{
		// The operator never reads managedFields, which can be as large as the
		// object itself, and every cached object and copy carries them. An
		// update without them keeps the server's existing entries.
		DefaultTransform: cache.TransformStripManagedFields(),
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Service{}:               {Label: managedBySelector},
			&appsv1.StatefulSet{}:           {Label: managedBySelector},
			&appsv1.Deployment{}:            {Label: managedBySelector},
			&corev1.ConfigMap{}:             {Label: managedBySelector},
			&corev1.Secret{}:                {Label: managedBySelector},
			&corev1.PersistentVolumeClaim{}: {Label: managedBySelector},
			&policyv1.PodDisruptionBudget{}: {Label: managedBySelector},
			// Pod is not explicitly watched but is cached due to r.List calls
			// in the ValkeyNode controller.
			&corev1.Pod{}: {Label: managedBySelector},
		},
	}
	if len(watchNamespaces) > 0 {
		setupLog.Info("Restricting cache to namespaces", "namespaces", watchNamespaces)
		cacheOpts.DefaultNamespaces = make(map[string]cache.Config, len(watchNamespaces))
		for _, ns := range watchNamespaces {
			cacheOpts.DefaultNamespaces[ns] = cache.Config{}
		}
	}

	restConfig := ctrl.GetConfigOrDie()
	// The operator still requests v1alpha1. Log that deprecation once, and
	// keep logging every other API warning.
	restConfig.WarningHandlerWithContext = newOnceDeprecationWarner()
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		Cache:                  cacheOpts,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		PprofBindAddress:       pprofAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "73d40801.valkey.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	valkeyPool := valkey.NewPool(valkey.DefaultIdleTTL, vclient.NewClient)
	if err := mgr.Add(valkeyPool); err != nil {
		setupLog.Error(err, "Failed to add Valkey client pool")
		os.Exit(1)
	}
	valkeyClients := controller.NewClientProvider(mgr.GetClient(), mgr.GetAPIReader(), valkeyPool)

	if err := (&controller.ValkeyClusterReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Recorder:      mgr.GetEventRecorder("valkeycluster-controller"),
		ValkeyClients: valkeyClients,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "ValkeyCluster")
		os.Exit(1)
	}

	// The RolePoller detects role changes that move nothing in Kubernetes (a
	// failover between two healthy pods) and pushes a trigger down this channel;
	// the ValkeyNode controller does the resolving and the writing.
	roleEvents := make(chan event.GenericEvent, roleEventBufferSize)

	if err := (&controller.ValkeyNodeReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Recorder:      mgr.GetEventRecorder("valkeynode-controller"),
		RoleEvents:    roleEvents,
		ValkeyClients: valkeyClients,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ValkeyNode")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.Add(&controller.RolePoller{
		Client:        mgr.GetClient(),
		ValkeyClients: valkeyClients,
		Interval:      controller.DefaultRolePollInterval,
		Events:        roleEvents,
	}); err != nil {
		setupLog.Error(err, "Failed to add role poller")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	startErr := mgr.Start(ctrl.SetupSignalHandler()) // blocks until shutdown
	// Reconciles and poller ticks have returned, unless the shutdown timeout
	// expired or the lease was lost. Close before the exit below, which would
	// skip a deferred call.
	valkeyPool.Close()
	if startErr != nil {
		setupLog.Error(startErr, "Failed to run manager")
		os.Exit(1)
	}
}

// loggerOptions binds the zap flags on fs. The default is production logging:
// JSON at info, and a malformed log call is logged instead of panicking.
// --zap-devel restores development logging.
func loggerOptions(fs *flag.FlagSet) *zap.Options {
	opts := &zap.Options{
		Development:     false,
		StacktraceLevel: zapcore.FatalLevel,
	}
	opts.BindFlags(fs)
	return opts
}

func imageFlags(fs *flag.FlagSet) {
	fs.StringVar(&controller.DefaultImage, "default-valkey-image", "",
		"Required. Valkey image used when spec.image is empty.")
	fs.StringVar(&controller.DefaultExporterImage, "default-exporter-image", "",
		"Required. Metrics exporter image used when spec.exporter.image is empty.")
}

func podAnnotationFlags(fs *flag.FlagSet) {
	total := 0
	fs.Func("default-pod-annotation", "Annotation every Valkey pod gets, as key=value (repeatable). "+
		"An entry of spec.podMetadata.annotations with the same key wins. Keys under valkey.io/ are reserved. "+
		"Changing the set rolls the pods of every cluster.", func(s string) error {
		key, value, found := strings.Cut(s, "=")
		if !found {
			return fmt.Errorf("default-pod-annotation %q is not key=value", s)
		}
		// The same check the API server makes on an annotation key.
		if errs := validation.IsQualifiedName(strings.ToLower(key)); len(errs) > 0 {
			return fmt.Errorf("default-pod-annotation key %q is not a valid annotation key: %s",
				key, strings.Join(errs, "; "))
		}
		if strings.HasPrefix(key, "valkey.io/") {
			return fmt.Errorf("default-pod-annotation key %q is under valkey.io/, which is reserved for the operator", key)
		}
		if _, dup := controller.DefaultPodAnnotations[key]; dup {
			return fmt.Errorf("default-pod-annotation key %q specified more than once", key)
		}
		// The API server refuses a pod whose annotations total more.
		if total += len(key) + len(value); total > apivalidation.TotalAnnotationSizeLimitB {
			return fmt.Errorf("default-pod-annotation flags total %d bytes, more than the %d a pod's annotations may",
				total, apivalidation.TotalAnnotationSizeLimitB)
		}
		if controller.DefaultPodAnnotations == nil {
			controller.DefaultPodAnnotations = make(map[string]string)
		}
		controller.DefaultPodAnnotations[key] = value
		return nil
	})
}

func validateDefaultImages() error {
	controller.DefaultImage = strings.TrimSpace(controller.DefaultImage)
	controller.DefaultExporterImage = strings.TrimSpace(controller.DefaultExporterImage)
	if controller.DefaultImage == "" {
		return fmt.Errorf("--default-valkey-image must not be empty")
	}
	if controller.DefaultExporterImage == "" {
		return fmt.Errorf("--default-exporter-image must not be empty")
	}
	return nil
}
