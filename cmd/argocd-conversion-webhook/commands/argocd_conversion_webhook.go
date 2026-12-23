package commands

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/server/conversion"
	"github.com/argoproj/argo-cd/v3/util/cli"
	"github.com/argoproj/argo-cd/v3/util/env"
)

const (
	cliName         = "argocd-conversion-webhook"
	defaultPort     = 8443
	defaultCertPath = "/tls/tls.crt"
	defaultKeyPath  = "/tls/tls.key"
)

func NewCommand() *cobra.Command {
	var (
		port        int
		tlsCertPath string
		tlsKeyPath  string
		serviceName string
		namespace   string
	)

	command := &cobra.Command{
		Use:               cliName,
		Short:             "Run the ArgoCD Application CRD conversion webhook server",
		Long:              "A lightweight server that handles conversion between Application API versions (v1alpha1 <-> v1beta1)",
		DisableAutoGenTag: true,
		RunE: func(c *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(c.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			vers := common.GetVersion()
			vers.LogStartupInfo("ArgoCD Conversion Webhook", nil)

			cli.SetLogFormat(cmdutil.LogFormat)
			cli.SetLogLevel(cmdutil.LogLevel)

			// Build list of hosts for self-signed cert generation. Service-derived
			// SANs are only added when both parts are set: empty values would
			// produce invalid DNS SANs (e.g. ".argocd.svc"), which the Secret-backed
			// certificate would then fail host verification against, forcing a
			// pointless regeneration on every pod start.
			hosts := []string{"localhost"}
			if serviceName != "" && namespace != "" {
				hosts = append(hosts,
					serviceName,
					fmt.Sprintf("%s.%s", serviceName, namespace),
					fmt.Sprintf("%s.%s.svc", serviceName, namespace),
					fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, namespace),
				)
			}

			// Set up in-cluster config for TLS secret access and CA bundle injection
			var kubeClient kubernetes.Interface
			restConfig, err := rest.InClusterConfig()
			if err != nil {
				log.Warnf("Not running in cluster, TLS secret persistence and CA bundle injection disabled: %v", err)
				restConfig = nil
			} else {
				kubeClient, err = kubernetes.NewForConfig(restConfig)
				if err != nil {
					log.Warnf("Failed to create kubernetes client, TLS secret persistence and CA bundle injection disabled: %v", err)
					restConfig = nil
					kubeClient = nil
				}
			}

			// Resolve the serving certificate: mounted files, then the keypair
			// persisted in the TLS Secret (created on first use, shared by all
			// replicas), then an ephemeral in-memory keypair for local runs. The
			// webhook only presents a server certificate, so no client CA is needed.
			cert, err := conversion.LoadServingCert(ctx, tlsCertPath, tlsKeyPath, hosts, kubeClient, namespace)
			if err != nil {
				return fmt.Errorf("failed to load serving certificate: %w", err)
			}
			tlsConfig := &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}

			// Reconcile the CRD's conversion config (service reference + CA
			// bundle) BEFORE the server starts listening. The shipped CRD
			// hardcodes codegen-time service defaults, so a non-default-
			// namespace install points at a nonexistent service until this
			// runs; and until the caBundle matches the cert we'll serve with,
			// any conversion request kube-apiserver routes to us would fail
			// x509 verification. Bounding pod-ready on a successful reconcile
			// (the server is what /readyz responds on, and it does not bind
			// its port until after this returns) eliminates that startup
			// window. Retry with exponential backoff so a transient apiserver
			// hiccup doesn't leave the pod broken until restart. On final
			// failure we still proceed in case the config is provisioned
			// externally (cert-manager, manual setup).
			if restConfig != nil && cert != nil {
				reconcileCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
				backoff := wait.Backoff{
					Duration: 500 * time.Millisecond,
					Factor:   2.0,
					Jitter:   0.1,
					Steps:    7,
					Cap:      10 * time.Second,
				}
				err := wait.ExponentialBackoffWithContext(reconcileCtx, backoff, func(ctx context.Context) (bool, error) {
					if err := conversion.ReconcileCRDConversionConfig(ctx, restConfig, cert, serviceName, namespace); err != nil {
						log.WithError(err).Warn("CRD conversion config reconciliation attempt failed, retrying")
						return false, nil
					}
					return true, nil
				})
				cancel()
				if err != nil {
					log.Warnf("Failed to reconcile Application CRD conversion config after retries (continuing — assume external management): %v", err)
				}
			}

			// Set up HTTP server with conversion handler
			mux := http.NewServeMux()
			mux.Handle("/convert", conversion.NewHandler())

			// Health check endpoint
			mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			})

			// Ready check endpoint
			mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			})

			server := &http.Server{
				Addr:      fmt.Sprintf(":%d", port),
				Handler:   mux,
				TLSConfig: tlsConfig,
				// Timeouts to prevent slow client attacks
				ReadTimeout:  10 * time.Second,
				WriteTimeout: 10 * time.Second,
				IdleTimeout:  60 * time.Second,
			}

			log.Infof("Starting conversion webhook server on port %d", port)

			// Run server in background
			errCh := make(chan error, 1)
			go func() {
				// TLS cert/key are already loaded in tlsConfig, so we pass empty strings
				if err := server.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- err
				}
				close(errCh)
			}()

			log.Infof("Started conversion webhook server on port %d", port)

			// Wait for shutdown signal or server error
			select {
			case err := <-errCh:
				return fmt.Errorf("server error: %w", err)
			case <-ctx.Done():
				log.Info("Received shutdown signal, shutting down gracefully...")
			}

			// Graceful shutdown
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer shutdownCancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				log.Errorf("Error during shutdown: %v", err)
			}

			log.Info("Server stopped")
			return nil
		},
	}

	command.Flags().IntVar(&port, "port", env.ParseNumFromEnv("ARGOCD_CONVERSION_WEBHOOK_PORT", defaultPort, 1, 65535), "Port to listen on")
	command.Flags().StringVar(&tlsCertPath, "tls-cert-path", env.StringFromEnv("ARGOCD_CONVERSION_WEBHOOK_TLS_CERT_PATH", defaultCertPath), "Path to TLS certificate file (if not provided, a self-signed cert will be generated)")
	command.Flags().StringVar(&tlsKeyPath, "tls-key-path", env.StringFromEnv("ARGOCD_CONVERSION_WEBHOOK_TLS_KEY_PATH", defaultKeyPath), "Path to TLS key file (if not provided, a self-signed key will be generated)")
	command.Flags().StringVar(&serviceName, "service-name", env.StringFromEnv("ARGOCD_CONVERSION_WEBHOOK_SERVICE_NAME", "argocd-conversion-webhook"), "Kubernetes service name (used for self-signed cert SANs)")
	command.Flags().StringVar(&namespace, "namespace", env.StringFromEnv("ARGOCD_CONVERSION_WEBHOOK_NAMESPACE", "argocd"), "Kubernetes namespace (used for self-signed cert SANs)")
	command.Flags().StringVar(&cmdutil.LogFormat, "logformat", env.StringFromEnv("ARGOCD_CONVERSION_WEBHOOK_LOGFORMAT", "text"), "Set the logging format. One of: json|text")
	command.Flags().StringVar(&cmdutil.LogLevel, "loglevel", env.StringFromEnv("ARGOCD_CONVERSION_WEBHOOK_LOGLEVEL", "info"), "Set the logging level. One of: trace|debug|info|warn|error")

	return command
}
