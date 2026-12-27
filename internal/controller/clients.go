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

package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	vclient "github.com/valkey-io/valkey-go"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	"github.com/valkey-io/valkey-operator/internal/valkey"
)

// connConfig is what a connection to a Valkey node needs beyond its address.
type connConfig struct {
	tls      *tls.Config
	username string
	password string
	// clientCertFallback presents the server certificate as a client
	// certificate. It is set only under clientAuth Optional or Disabled, and
	// used only to retry a dial refused by a pod that still requires a client
	// certificate: one that has not restarted since a roll from Required.
	clientCertFallback *clientCertFallback
}

// clientCertFallback is the TLS config a clientAuth-roll retry presents and
// the pool token it dials under. The config is the one Required builds from
// the same secret, so the token is Required's too, and a retry shares the
// pooled client of a caller that still sees the node as Required.
type clientCertFallback struct {
	tls   *tls.Config
	token string
}

// clientCertRefusedErrors are the errors a pod that requires a client
// certificate refuses a dial with when none is presented: "certificate
// required" under TLS 1.3, and "handshake failure" under TLS 1.2, which has
// no certificate_required alert. Under TLS 1.3 the client has already sent
// the Valkey HELLO command when the server refuses, and the server closes
// with it unread, so the client can see the reset before the alert.
var clientCertRefusedErrors = []string{"certificate required", "handshake failure", "connection reset by peer"}

// clientCertificateRefused reports whether err is one of
// clientCertRefusedErrors. Over TCP the TLS alert is an unexported type, so
// only its text identifies it.
func clientCertificateRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := err.Error()
	return slices.ContainsFunc(clientCertRefusedErrors, func(e string) bool { return strings.Contains(msg, e) })
}

// clientOption is the option for a single-node client to address (host:port).
func clientOption(address string, cfg connConfig) vclient.ClientOption {
	return vclient.ClientOption{
		InitAddress:       []string{address},
		ForceSingleClient: true,              // Don't connect to another cluster node.
		ClientName:        "valkey-operator", // Names the connection in CLIENT LIST.
		Username:          cfg.username,
		Password:          cfg.password,
		TLSConfig:         cfg.tls,
		// valkey-go defaults to data-plane sizes: up to 4 connections per
		// client, each with 0.5 MiB buffers either way and a 1024-entry ring.
		// Tuned to this controller's usage: one connection shared by the
		// poller and both reconcilers, each issuing a few commands, CLUSTER
		// NODES the largest response and CLUSTER MIGRATESLOTS the largest
		// request. Exceeding a buffer costs a flush, no error. The pool keeps
		// a client per node, so these sizes are paid once per node.
		PipelineMultiplex:   -1, // at most 1 connection, not the default 4
		ReadBufferEachConn:  4 * 1024,
		WriteBufferEachConn: 4 * 1024,
		RingScaleEachConn:   4, // 2^4 slots, used by concurrent ops only
	}
}

// ClientProvider hands out pooled Valkey clients. The provider owns every
// client it returns; callers never call Close on one. A TLS config built from
// a secret is reused for up to tlsConfigTTL, and rebuilt on the next lookup
// after a dial fails.
type ClientProvider interface {
	// ForCluster resolves the cluster's TLS config and operator credentials
	// once and returns a DialFunc that returns the pooled client for any of
	// its nodes. It can dial a pod the roll has not reached with the serverName
	// and clientAuth of its ValkeyNode instead. It returns an error only when the
	// operator password cannot be read or is empty. A TLS config that cannot be
	// built fails each dial instead.
	ForCluster(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (valkey.DialFunc, error)

	// ForNode returns the pooled client for the node's pod. It returns an
	// error when the node has no pod IP or cluster label, the TLS config cannot
	// be built, the operator password cannot be read or is empty, or the dial
	// fails. On error the client is nil.
	ForNode(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (vclient.Client, error)
}

// NewClientProvider returns a ClientProvider that takes its clients from
// pool. c reads the operator password secret, apiReader the TLS secret.
func NewClientProvider(c client.Client, apiReader client.Reader, pool *valkey.Pool) ClientProvider {
	return &provider{client: c, apiReader: apiReader, pool: pool, tlsConfigs: newTLSConfigCache()}
}

type provider struct {
	client     client.Client
	apiReader  client.Reader
	pool       *valkey.Pool
	tlsConfigs *tlsConfigCache
}

// tlsConfigTTL is how long a TLS config built from a secret is reused before
// the secret is read again.
const tlsConfigTTL = 10 * time.Second

// tlsConfigKey is every input a TLS config is built from.
type tlsConfigKey struct {
	namespace  string
	secretName string
	serverName string
	clientCert bool
}

// builtTLSConfig is a TLS config, its clientAuth-roll fallback, and its pool
// token. readAt is taken before
// the secret is read, so an entry never outlives a change to the secret by
// more than tlsConfigTTL.
type builtTLSConfig struct {
	cfg *tls.Config
	// fallback presents the server certificate; nil unless clientAuth is
	// Optional or Disabled. See connConfig.clientCertFallback.
	fallback *clientCertFallback
	token    string
	version  string // the secret's resourceVersion
	readAt   time.Time
	// forgotten marks a forget at readAt. It holds no config, and keeps a
	// build whose read started earlier from being stored.
	forgotten bool
}

// tlsConfigCache keeps the TLS configs built from server certificate secrets,
// which the manager cache does not hold, so that a client lookup does not
// read the secret from the API server each time. Callers share an entry's
// config and must not modify it.
type tlsConfigCache struct {
	mu      sync.Mutex
	entries map[tlsConfigKey]builtTLSConfig
	// now is time.Now; tests replace it.
	now func() time.Time
}

func newTLSConfigCache() *tlsConfigCache {
	return &tlsConfigCache{entries: map[tlsConfigKey]builtTLSConfig{}, now: time.Now}
}

// get returns the entry for key if it holds a config whose secret was read
// less than tlsConfigTTL ago.
func (c *tlsConfigCache) get(key tlsConfigKey) (builtTLSConfig, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.forgotten || c.now().Sub(e.readAt) >= tlsConfigTTL {
		return builtTLSConfig{}, false
	}
	return e, true
}

// put stores e for key, unless the entry there was read or forgotten later,
// and drops every expired entry, so the config of a secret that is no longer
// dialled does not stay in memory.
func (c *tlsConfigCache) put(key tlsConfigKey, e builtTLSConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	maps.DeleteFunc(c.entries, func(_ tlsConfigKey, old builtTLSConfig) bool {
		return now.Sub(old.readAt) >= tlsConfigTTL
	})
	if cur, ok := c.entries[key]; ok && cur.readAt.After(e.readAt) {
		return
	}
	c.entries[key] = e
}

// forget replaces the entry for key with a marker of when it ran, so that a
// build whose read started earlier is not stored. A config whose token is not
// token was built from another version of the secret than the one that
// failed, and is kept.
func (c *tlsConfigCache) forget(key tlsConfigKey, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok && !e.forgotten && e.token != token {
		return
	}
	c.entries[key] = builtTLSConfig{readAt: c.now(), forgotten: true}
}

// tlsConfigKeyFor returns the cache key for spec, and false when spec names
// no server certificate secret.
func tlsConfigKeyFor(namespace string, spec *valkeyiov1alpha1.NodeTLSSpec) (tlsConfigKey, bool) {
	if spec == nil || spec.Certificates.Server.SecretName == "" {
		return tlsConfigKey{}, false
	}
	return tlsConfigKey{
		namespace:  namespace,
		secretName: spec.Certificates.Server.SecretName,
		serverName: spec.ServerName,
		clientCert: spec.RequiresClientCertificate(),
	}, true
}

// tlsConfig returns the TLS config for spec, its clientAuth-roll fallback,
// and a token that changes whenever the config would. All are empty when spec
// names no server certificate secret. A config is reused for tlsConfigTTL after its secret is read, or
// until forgetTLSConfig drops it. A failed build is not kept.
func (p *provider) tlsConfig(ctx context.Context, namespace string, spec *valkeyiov1alpha1.NodeTLSSpec) (builtTLSConfig, error) {
	key, tlsOn := tlsConfigKeyFor(namespace, spec)
	if !tlsOn {
		return builtTLSConfig{}, nil
	}
	if e, cached := p.tlsConfigs.get(key); cached {
		return e, nil
	}
	readAt := p.tlsConfigs.now()
	cfg, fallbackCfg, resourceVersion, err := getTLSConfigWithFallback(ctx, p.apiReader, key.secretName, key.serverName, namespace, key.clientCert, !key.clientCert)
	if err != nil {
		return builtTLSConfig{}, err
	}
	built := builtTLSConfig{cfg: cfg, token: tlsToken(key, resourceVersion), version: resourceVersion}
	if fallbackCfg != nil {
		built = tlsConfigFor(key, fallbackCfg, resourceVersion)
	}
	built.readAt = readAt
	p.tlsConfigs.put(key, built)
	return built, nil
}

// tlsConfigFor returns the TLS config for key, with its clientAuth-roll fallback
// unless key presents a client certificate. withCert presents the certificate of
// key's secret at version.
func tlsConfigFor(key tlsConfigKey, withCert *tls.Config, version string) builtTLSConfig {
	cfg := withCert.Clone()
	cfg.ServerName = key.serverName
	b := builtTLSConfig{cfg: cfg, token: tlsToken(key, version), version: version}
	if !key.clientCert {
		key.clientCert = true
		b.fallback = &clientCertFallback{tls: cfg.Clone(), token: tlsToken(key, version)}
		cfg.Certificates = nil
	}
	return b
}

// tlsToken is the pool token of the config built for key from the secret at
// resourceVersion.
func tlsToken(key tlsConfigKey, resourceVersion string) string {
	return fmt.Sprintf("%s/%s/%s/%t", key.secretName, resourceVersion, key.serverName, key.clientCert)
}

// dialPooled returns the pooled client for address built from cfg. A dial
// refused for presenting no client certificate is retried once with
// cfg.clientCertFallback, under its token. The pool keeps one client per
// address, so each call still tries cfg first, and a pod whose ValkeyNode the
// roll has just changed refuses one handshake per call until it restarts.
func (p *provider) dialPooled(ctx context.Context, address string, cfg connConfig, token string) (vclient.Client, error) {
	c, err := p.pool.Get(ctx, clientOption(address, cfg), token)
	if err == nil || cfg.clientCertFallback == nil || !clientCertificateRefused(err) {
		return c, err
	}
	logf.FromContext(ctx).V(1).Info("dial refused without a client certificate, retrying with one",
		"address", address, "error", err.Error())
	retry := cfg
	retry.tls = cfg.clientCertFallback.tls
	retry.clientCertFallback = nil
	c, retryErr := p.pool.Get(ctx, clientOption(address, retry), cfg.clientCertFallback.token)
	if retryErr != nil {
		return nil, fmt.Errorf("%w; retry with the server certificate: %w", err, retryErr)
	}
	return c, nil
}

// forgetTLSConfig drops the TLS config kept for spec while it is the one with
// token, so the next lookup reads its secret. A failed dial calls it with the
// token of the cached config it used or copied, since the certificate may have
// changed.
func (p *provider) forgetTLSConfig(namespace string, spec *valkeyiov1alpha1.NodeTLSSpec, token string) {
	if key, tlsOn := tlsConfigKeyFor(namespace, spec); tlsOn {
		p.tlsConfigs.forget(key, token)
	}
}

// operatorPassword reads the operator password from the cluster's system
// passwords Secret. The operator always connects as operatorUser, so a missing
// Secret or an empty password is an error.
func (p *provider) operatorPassword(ctx context.Context, clusterName, namespace string) (string, error) {
	password, err := fetchSystemUserPassword(ctx, operatorUser, p.client, clusterName, namespace)
	if err != nil {
		return "", fmt.Errorf("operator password: %w", err)
	}
	if password == "" {
		return "", fmt.Errorf("operator password: secret %s has no %s key", getSystemPasswordSecretName(clusterName), operatorUser)
	}
	return password, nil
}

func (p *provider) ForCluster(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster) (valkey.DialFunc, error) {
	password, err := p.operatorPassword(ctx, cluster.Name, cluster.Namespace)
	if err != nil {
		return nil, err
	}

	tlsSpec := nodeTLSFromCluster(cluster)
	built, err := p.tlsConfig(ctx, cluster.Namespace, tlsSpec)
	if err != nil {
		// Fail each dial, not the caller: the cluster reconcile still has
		// ValkeyNodes to create while the secret is being issued.
		logf.FromContext(ctx).Error(err, "failed to build TLS config for cluster state",
			"secretName", tlsSpec.Certificates.Server.SecretName)
		tlsErr := fmt.Errorf("TLS config: %w", err)
		return func(context.Context, string) (vclient.Client, error) {
			return nil, tlsErr
		}, nil
	}
	namespace := cluster.Namespace
	byPodIP := p.nodeTLSConfigs(ctx, cluster, tlsSpec, built)

	return func(ctx context.Context, address string) (vclient.Client, error) {
		host, _, _ := net.SplitHostPort(address)
		configs, ok := byPodIP[host]
		if !ok {
			configs = []builtTLSConfig{built}
		}
		var errs []error
		for _, b := range configs {
			cfg := connConfig{tls: b.cfg, clientCertFallback: b.fallback, username: operatorUser, password: password}
			c, err := p.dialPooled(ctx, address, cfg, b.token)
			if err == nil {
				return c, nil
			}
			errs = append(errs, err)
			if _, wrongName := errors.AsType[x509.HostnameError](err); !wrongName {
				break
			}
		}
		p.forgetTLSConfig(namespace, tlsSpec, built.token)
		return nil, errors.Join(errs...)
	}, nil
}

// nodeTLSConfigs returns, by pod IP, the TLS configs to try in turn for each pod
// whose ValkeyNode has another serverName or clientAuth than the cluster. The
// roll changes a ValkeyNode just before it restarts the pod, so a pod it has not
// reached runs its ValkeyNode's settings. Each config is built, the one of the
// cluster's tlsSpec, or a copy of it, so a Secret from another CA fails these
// dials too. That holds the roll before any pod restarts.
func (p *provider) nodeTLSConfigs(ctx context.Context, cluster *valkeyiov1alpha1.ValkeyCluster, tlsSpec *valkeyiov1alpha1.NodeTLSSpec, built builtTLSConfig) map[string][]builtTLSConfig {
	clusterKey, tlsOn := tlsConfigKeyFor(cluster.Namespace, tlsSpec)
	if !tlsOn {
		return nil
	}
	nodes := &valkeyiov1alpha1.ValkeyNodeList{}
	if err := p.client.List(ctx, nodes, client.InNamespace(cluster.Namespace), client.MatchingLabels{LabelCluster: cluster.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list ValkeyNodes, dialling every pod with the cluster's TLS settings")
		return nil
	}
	withCert := built.cfg
	if built.fallback != nil {
		withCert = built.fallback.tls
	}
	configs := map[string][]builtTLSConfig{}
	for _, node := range ownedValkeyNodes(cluster, nodes) {
		key := clusterKey
		key.serverName = nodeTLSServerName(node)
		key.clientCert = node.Spec.TLS.RequiresClientCertificate()
		if key == clusterKey {
			continue
		}
		config := tlsConfigFor(key, withCert, built.version)
		configs[node.Status.PodIP] = []builtTLSConfig{config}
		// Only the roll corrects a wrong serverName on a ValkeyNode, and it holds
		// at a pod the operator cannot reach, so the cluster's is tried too. It
		// goes first, on every lookup: once the pod has loaded the new
		// certificate, a pooled client made with the old name can never reconnect.
		if key.serverName != clusterKey.serverName {
			configs[node.Status.PodIP] = []builtTLSConfig{built, config}
		}
	}
	// If pods cannot restart onto the certificate in the cluster's Secret, dial
	// every pod with the cluster's settings only. A pod that refuses them then
	// holds the roll before any pod restarts.
	if len(configs) == 0 || !canRestartOnto(withCert) {
		return nil
	}
	return configs
}

// canRestartOnto reports whether a pod that cfg verifies can restart onto cfg's
// certificate: it is valid for cfg.ServerName, as a server's and as a client's
// since pods present it to each other both ways, and comes from the only CA in
// ca.crt. With a second CA there, the pod and its peers may trust just that one,
// and the peers would refuse the restarted pod. Valkey's OpenSSL is stricter than
// Go here: it needs the CA to be a root, a key usage that allows signatures, and
// extended key usages by name, not "any", all along the chain.
func canRestartOnto(cfg *tls.Config) bool {
	if len(cfg.Certificates) == 0 {
		return false
	}
	leaf := cfg.Certificates[0].Leaf
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return false
	}
	intermediates := x509.NewCertPool()
	for _, der := range cfg.Certificates[0].Certificate[1:] {
		if c, err := x509.ParseCertificate(der); err == nil {
			intermediates.AddCert(c)
		}
	}
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		chains, err := leaf.Verify(x509.VerifyOptions{
			DNSName: cfg.ServerName, Roots: cfg.RootCAs, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{usage},
		})
		if err != nil || slices.ContainsFunc(chains[0], func(c *x509.Certificate) bool {
			return len(c.ExtKeyUsage) > 0 && !slices.Contains(c.ExtKeyUsage, usage)
		}) {
			return false
		}
		ca := chains[0][len(chains[0])-1]
		root := x509.NewCertPool()
		root.AddCert(ca)
		if !cfg.RootCAs.Equal(root) || !bytes.Equal(ca.RawSubject, ca.RawIssuer) {
			return false
		}
	}
	return true
}

func (p *provider) ForNode(ctx context.Context, node *valkeyiov1alpha1.ValkeyNode) (vclient.Client, error) {
	if node.Status.PodIP == "" {
		return nil, fmt.Errorf("node %s has no pod IP", node.Name)
	}
	clusterName := node.Labels[LabelCluster]
	if clusterName == "" {
		return nil, fmt.Errorf("node %s has no %s label", node.Name, LabelCluster)
	}
	tlsSpec := node.Spec.TLS
	if tlsSpec != nil {
		tlsSpec = tlsSpec.DeepCopy()
		tlsSpec.ServerName = nodeTLSServerName(node)
	}
	built, err := p.tlsConfig(ctx, node.Namespace, tlsSpec)
	if err != nil {
		return nil, fmt.Errorf("TLS config: %w", err)
	}
	password, err := p.operatorPassword(ctx, clusterName, node.Namespace)
	if err != nil {
		return nil, err
	}
	cfg := connConfig{tls: built.cfg, clientCertFallback: built.fallback, username: operatorUser, password: password}

	c, err := p.dialPooled(ctx, net.JoinHostPort(node.Status.PodIP, strconv.Itoa(DefaultPort)), cfg, built.token)
	if err != nil {
		p.forgetTLSConfig(node.Namespace, tlsSpec, built.token)
		return nil, err
	}
	return c, nil
}
