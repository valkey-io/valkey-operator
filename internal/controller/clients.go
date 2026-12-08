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
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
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
	// clientCertFallback presents the node's own server certificate as a
	// client certificate. During a clientAuth roll (Required to Optional or
	// Disabled) pods that have not restarted yet still demand a client
	// certificate the primary configuration no longer presents; a dial
	// refused at the handshake is retried once with this configuration so
	// the roll keeps moving instead of stalling in Reconciling. It is nil
	// unless clientAuth is Optional or Disabled, and is only ever used for
	// that retry, keeping the certificateUser ACL posture documented in
	// docs/mtls.md intact.
	clientCertFallback *tls.Config
}

// clientCertRefusedErrors lists the handshake-refusal spellings that arm the
// clientAuth-roll fallback retry. TLS 1.3 surfaces the server demand as
// "certificate required"; the certificate_required alert does not exist in
// TLS 1.2, so a node enforcing clientAuth.mode: Required on a
// tls-protocols: TLSv1.2 port instead refuses the dial with a generic
// "handshake failure". Both spellings mean the same pod state during a
// clientAuth roll, so both arm the retry.
var clientCertRefusedErrors = []string{"certificate required", "handshake failure"}

// clientCertificateRefused reports whether err is a dial refusal caused by
// the server demanding a client certificate the configuration did not
// present -- the posture of a pod still enforcing clientAuth.mode:
// Required from before a clientAuth roll. It matches the TLS 1.3
// "certificate required" alert and the TLS 1.2 "handshake failure" form.
func clientCertificateRefused(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, clientCertRefusedErrors[0]) || strings.Contains(msg, clientCertRefusedErrors[1])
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
	// its nodes. It returns an error only when the operator password cannot be
	// read or is empty. A TLS config that cannot be built fails each dial
	// instead.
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
	fallback *tls.Config
	token    string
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
func (p *provider) tlsConfig(ctx context.Context, namespace string, spec *valkeyiov1alpha1.NodeTLSSpec) (*tls.Config, *tls.Config, string, error) {
	key, tlsOn := tlsConfigKeyFor(namespace, spec)
	if !tlsOn {
		return nil, nil, "", nil
	}
	if e, cached := p.tlsConfigs.get(key); cached {
		return e.cfg, e.fallback, e.token, nil
	}
	readAt := p.tlsConfigs.now()
	cfg, fallback, resourceVersion, err := getTLSConfigWithFallback(ctx, p.apiReader, key.secretName, key.serverName, namespace, key.clientCert, !key.clientCert)
	if err != nil {
		return nil, nil, "", err
	}
	token := fmt.Sprintf("%s/%s/%s/%t", key.secretName, resourceVersion, key.serverName, key.clientCert)
	p.tlsConfigs.put(key, builtTLSConfig{cfg: cfg, fallback: fallback, token: token, readAt: readAt})
	return cfg, fallback, token, nil
}

// dialPooled returns the pooled client for address built from cfg, retrying
// once with the clientAuth-roll fallback when the dial is refused by a pod
// that still demands a client certificate. The retry dials under the token
// plus a client-cert suffix. Each dial still tries cfg first, so a pod that
// has not restarted yet refuses one handshake per dial until it restarts; the
// pool keeps one client per address, and the fallback client replaces the
// one for cfg there.
func (p *provider) dialPooled(ctx context.Context, address string, cfg connConfig, token string) (vclient.Client, error) {
	c, err := p.pool.Get(ctx, clientOption(address, cfg), token)
	if err == nil || cfg.clientCertFallback == nil || !clientCertificateRefused(err) {
		return c, err
	}
	logf.FromContext(ctx).V(1).Info("node still requires a client certificate, retrying with one",
		"address", address)
	retry := cfg
	retry.tls = cfg.clientCertFallback
	retry.clientCertFallback = nil
	return p.pool.Get(ctx, clientOption(address, retry), token+"/client-cert")
}

// forgetTLSConfig drops the TLS config kept for spec while it is the one with
// token, so the next lookup reads its secret. A failed dial calls it with the
// token of the config it used, since the certificate may have changed.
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
	cfg := connConfig{username: operatorUser, password: password}

	tlsSpec := nodeTLSFromCluster(cluster)
	tlsCfg, fallbackCfg, token, err := p.tlsConfig(ctx, cluster.Namespace, tlsSpec)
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
	cfg.tls = tlsCfg
	cfg.clientCertFallback = fallbackCfg
	namespace := cluster.Namespace

	return func(ctx context.Context, address string) (vclient.Client, error) {
		c, err := p.dialPooled(ctx, address, cfg, token)
		if err != nil {
			p.forgetTLSConfig(namespace, tlsSpec, token)
			return nil, err
		}
		return c, nil
	}, nil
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
	tlsCfg, fallbackCfg, token, err := p.tlsConfig(ctx, node.Namespace, tlsSpec)
	if err != nil {
		return nil, fmt.Errorf("TLS config: %w", err)
	}
	password, err := p.operatorPassword(ctx, clusterName, node.Namespace)
	if err != nil {
		return nil, err
	}
	cfg := connConfig{tls: tlsCfg, clientCertFallback: fallbackCfg, username: operatorUser, password: password}

	c, err := p.dialPooled(ctx, net.JoinHostPort(node.Status.PodIP, strconv.Itoa(DefaultPort)), cfg, token)
	if err != nil {
		p.forgetTLSConfig(node.Namespace, tlsSpec, token)
		return nil, err
	}
	return c, nil
}
