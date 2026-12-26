/*
Copyright 2026.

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
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	authimpl "github.com/kagent-dev/kagent/go/core/internal/httpserver/auth"
	"github.com/kagent-dev/kagent/go/core/internal/namespaceauth"
	"github.com/kagent-dev/kagent/go/core/internal/namespacefile"
	"github.com/kagent-dev/kagent/go/core/pkg/app"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
	"github.com/kagent-dev/kagent/go/core/pkg/config"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

func main() {
	path := flag.String("config", "/etc/kagent/controller.yaml", "Controller configuration file")
	check := flag.Bool("check-config", false, "Validate configuration and referenced files, then exit")
	level := flag.String("log-level", "", "Override the configured logging level")
	var access accessFlags
	flag.StringVar(&access.policy, "authorization-config", "", "Authorization policy file that grants namespaces to groups; empty permits every action")
	flag.StringVar(&access.namespaces, "namespaces-file", "", "File of more namespaces to watch, each with the groups that may change or use its agents; it may change while the controller runs")
	flag.StringVar(&access.stops, "stops-configmap", "", "namespace/name of the ConfigMap with the stops of agents in Git; the controller then obeys it and the stops on each namespace")
	flag.StringVar(&access.oidcIssuer, "oidc-issuer", "", "OIDC issuer whose signature trusted-proxy bearer tokens must carry; empty trusts the proxy")
	flag.StringVar(&access.oidcCAFile, "oidc-ca-file", "", "PEM bundle added to the system roots to reach the OIDC issuer")
	flag.StringVar(&access.oidcAudience, "oidc-audience", "", "Comma-separated audiences, such as the proxy's client ID, that a verified token may carry")
	flag.Parse()
	if err := run(*path, *check, *level, access); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// authorizationReloadInterval bounds how often the authorization policy file is
// checked for changes. A mounted ConfigMap takes longer than this to update.
const authorizationReloadInterval = 10 * time.Second

// accessFlags select how the controller verifies and authorizes callers.
type accessFlags struct {
	policy       string
	namespaces   string
	stops        string
	oidcIssuer   string
	oidcCAFile   string
	oidcAudience string
}

// validate rejects combinations that would leave a policy relying on
// unverified groups, or that configure verification nothing uses.
func (f accessFlags) validate(mode string) error {
	if f.oidcIssuer == "" && (f.oidcCAFile != "" || f.oidcAudience != "") {
		return fmt.Errorf("--oidc-ca-file and --oidc-audience require --oidc-issuer")
	}
	if f.oidcIssuer != "" && mode != "trusted-proxy" {
		return fmt.Errorf("--oidc-issuer requires server.auth.mode trusted-proxy, not %q", mode)
	}
	if f.oidcIssuer != "" && f.oidcAudience == "" {
		return fmt.Errorf("--oidc-issuer requires --oidc-audience")
	}
	// The trusted-proxy authenticator otherwise accepts any well-formed JWT, so
	// a caller that reaches the controller directly could claim any group.
	if f.policy != "" && mode == "trusted-proxy" && f.oidcIssuer == "" {
		return fmt.Errorf("--authorization-config in trusted-proxy mode requires --oidc-issuer")
	}
	return nil
}

func (f accessFlags) audiences() []string {
	return strings.Split(f.oidcAudience, ",")
}

func run(path string, check bool, level string, access accessFlags) error {
	cfg := &configv1.ControllerConfig{}
	if err := config.Load(path, cfg); err != nil {
		return err
	}
	config.DefaultController(cfg)
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "log-level" {
			cfg.Logging.Level = &level
		}
	})
	if err := config.Validate(cfg); err != nil {
		return err
	}
	config.ResolveControllerPaths(cfg, path)
	paths := []string{cfg.GetDatabase().GetReadWrite().GetUrlFile(), cfg.GetPush().GetSigningPrivateKeyFile()}
	// The owner login is unused when migrations are skipped, and its Secret may not be mounted.
	if !cfg.GetDatabase().GetSkipMigrations() {
		paths = append(paths, cfg.GetDatabase().GetOwner().GetUrlFile())
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, err := config.ReadSecret(path); err != nil {
			return err
		}
	}
	if path := cfg.GetPush().GetPreviousSigningPrivateKeyFile(); path != "" {
		if _, err := config.ReadSecret(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	anthropicSelfHostedSandboxesConfig, err := loadAnthropicSelfHostedSandboxesConfig(os.Getenv) //nolint:forbidigo // Registered integration settings read once at the executable boundary.
	if err != nil {
		slog.Default().Error("anthropic self-hosted sandboxes disabled due to invalid configuration", "error", err)
		anthropicSelfHostedSandboxesConfig = nil
	}
	mode := cfg.GetServer().GetAuth().GetMode()
	if err := access.validate(mode); err != nil {
		return err
	}
	var authorizer auth.CollectionAuthorizer
	var namespaces *namespaceauth.Authorizer
	if access.policy != "" {
		var err error
		if namespaces, err = namespaceauth.NewAuthorizer(access.policy, authorizationReloadInterval); err != nil {
			return err
		}
		authorizer = namespaces
	}
	if access.namespaces != "" {
		if len(cfg.GetKubernetes().GetWatchNamespaces()) == 0 {
			return fmt.Errorf("--namespaces-file requires kubernetes.watchNamespaces")
		}
		added, err := namespacefile.Open(access.namespaces, authorizationReloadInterval)
		if err != nil {
			return err
		}
		if namespaces != nil {
			namespaces.Add(added)
		}
	}
	if check {
		return nil
	}
	if err := app.SetupLogger(cfg.GetLogging().GetLevel(), logging.WithOTLP(cfg.GetTelemetry().GetBridgeLogs())); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if namespaces != nil && namespaces.Empty() {
		slog.Default().WarnContext(ctx, "the authorization policy grants nothing, so every caller is denied", "path", access.policy)
	}
	if namespaces != nil && mode == "insecure" {
		slog.Default().WarnContext(ctx, "insecure mode carries no groups, so the authorization policy denies every user caller")
	}
	authenticator, err := controllerAuthenticator(mode, cfg.GetServer().GetAuth().GetUserIdClaim())
	if err != nil {
		return err
	}
	if access.oidcIssuer != "" {
		verifier, err := authimpl.NewOIDCVerifier(ctx, access.oidcIssuer, access.oidcCAFile, access.audiences())
		if err != nil {
			return err
		}
		authenticator = authimpl.NewVerifiedProxyAuthenticator(cfg.GetServer().GetAuth().GetUserIdClaim(), verifier)
	}
	// These downward-API inputs describe this pod, not runtime defaults.
	podTelemetryDefaults(cfg, os.Getenv) //nolint:forbidigo // Private pod identity supplied by Helm.
	options := app.Options{Authenticator: authenticator, Authorizer: authorizer, AnthropicSelfHostedSandboxes: anthropicSelfHostedSandboxesConfig, NamespacesFile: access.namespaces, StopsConfigMap: access.stops}
	if err := app.Run(ctx, cfg, options); err != nil {
		slog.Default().ErrorContext(ctx, "controller stopped", "error", err)
		return err
	}
	return nil
}

func controllerAuthenticator(mode, userIDClaim string) (auth.AuthProvider, error) {
	switch mode {
	case "insecure":
		return &authimpl.InsecureAuthenticator{}, nil
	case "trusted-proxy":
		return authimpl.NewProxyAuthenticator(userIDClaim), nil
	default:
		return nil, fmt.Errorf("unsupported server.auth.mode %q", mode)
	}
}

func podTelemetryDefaults(cfg *configv1.ControllerConfig, getenv func(string) string) {
	if cfg.Telemetry.ResourceAttributes == nil {
		cfg.Telemetry.ResourceAttributes = map[string]string{}
	}
	for key, value := range map[string]string{
		"k8s.pod.name":        getenv("K8S_POD_NAME"),
		"k8s.pod.uid":         getenv("K8S_POD_UID"),
		"service.instance.id": getenv("K8S_POD_UID"),
		"k8s.node.name":       getenv("K8S_NODE_NAME"),
		"k8s.namespace.name":  cfg.GetKubernetes().GetNamespace(),
		"k8s.container.name":  "controller",
	} {
		if _, set := cfg.Telemetry.ResourceAttributes[key]; !set && value != "" {
			cfg.Telemetry.ResourceAttributes[key] = value
		}
	}
}
