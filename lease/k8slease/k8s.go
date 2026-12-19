// Package k8slease 用 Kubernetes coordination.k8s.io/v1 Lease 实现租约。
//
// 使用薄 REST client（不依赖 client-go）；适合 in-cluster strict 模式。
// ServiceAccount 需要该 namespace 下 leases 的 get/create/update 权限。
package k8slease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/lease"
)

const (
	defaultServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// Config 是 K8s Lease 配置。
type Config struct {
	Namespace string
	Owner     string
	BaseURL   string
	Token     string
	CAFile    string
	// HTTPClient 可注入测试 client；注入后跳过 ServiceAccount Token/CA 文件读取，
	// 显式 Token 仍会作为 Authorization 头发送。
	HTTPClient *http.Client
}

// Assigner 是 K8s Lease 实现。
type Assigner struct {
	namespace string
	owner     string
	baseURL   string
	token     string
	client    *http.Client
}

type leaseObject struct {
	Metadata struct {
		Name            string            `json:"name,omitempty"`
		Namespace       string            `json:"namespace,omitempty"`
		ResourceVersion string            `json:"resourceVersion,omitempty"`
		Labels          map[string]string `json:"labels,omitempty"`
	} `json:"metadata"`
	Spec leaseSpec `json:"spec"`
}

type leaseSpec struct {
	HolderIdentity       string `json:"holderIdentity,omitempty"`
	LeaseDurationSeconds int32  `json:"leaseDurationSeconds,omitempty"`
	AcquireTime          string `json:"acquireTime,omitempty"`
	RenewTime            string `json:"renewTime,omitempty"`
	LeaseTransitions     int32  `json:"leaseTransitions,omitempty"`
}

// New 创建 K8s Lease assigner。
func New(cfg Config) (*Assigner, error) {
	return newWithServiceAccountDir(cfg, defaultServiceAccountDir)
}

// newWithServiceAccountDir 是内部 ServiceAccount 目录注入入口，测试用它验证
// token/ca 文件读取而无需真实集群挂载（#397）。
func newWithServiceAccountDir(cfg Config, serviceAccountDir string) (*Assigner, error) {
	if cfg.Owner == "" {
		return nil, errors.New("k8slease: owner is required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if cfg.BaseURL == "" {
		host := os.Getenv("KUBERNETES_SERVICE_HOST")
		port := os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("k8slease: KUBERNETES_SERVICE_HOST/PORT not set")
		}
		cfg.BaseURL = "https://" + host + ":" + port
	}
	client := cfg.HTTPClient
	token := cfg.Token
	if client == nil {
		caFile := cfg.CAFile
		if caFile == "" {
			caFile = filepath.Join(serviceAccountDir, "ca.crt")
		}
		if token == "" {
			b, err := os.ReadFile(filepath.Join(serviceAccountDir, "token"))
			if err != nil {
				return nil, fmt.Errorf("k8slease: read token: %w", err)
			}
			token = strings.TrimSpace(string(b))
		}
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("k8slease: read ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("k8slease: invalid ca")
		}
		tlsConfig.RootCAs = pool
		client = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: tlsConfig,
			},
		}
	}
	return &Assigner{
		namespace: cfg.Namespace,
		owner:     cfg.Owner,
		baseURL:   strings.TrimRight(cfg.BaseURL, "/"),
		token:     token,
		client:    client,
	}, nil
}

func leaseName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "remilia-" + hex.EncodeToString(sum[:20])
}

func (a *Assigner) itemURL(key string) string {
	return fmt.Sprintf("%s/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s",
		a.baseURL, a.namespace, leaseName(key))
}

func (a *Assigner) collectionURL() string {
	return fmt.Sprintf("%s/apis/coordination.k8s.io/v1/namespaces/%s/leases",
		a.baseURL, a.namespace)
}

func (a *Assigner) do(ctx context.Context, method, url string, body []byte, out any) (int, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil {
		if err := jsonx.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (a *Assigner) get(ctx context.Context, key string) (*leaseObject, int, error) {
	var obj leaseObject
	code, err := a.do(ctx, http.MethodGet, a.itemURL(key), nil, &obj)
	if err != nil {
		return nil, code, err
	}
	return &obj, code, nil
}

// Acquire 抢租约；已被持有返回 lease.ErrHeld。
func (a *Assigner) Acquire(ctx context.Context, key string, ttl time.Duration) (lease.Lease, error) {
	if key == "" {
		return lease.Lease{}, errors.New("k8slease: empty key")
	}
	if ttl <= 0 {
		return lease.Lease{}, errors.New("k8slease: ttl must be positive")
	}
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	seconds := max(int32((ttl+time.Second-1)/time.Second), 1)
	for range 5 {
		obj, code, err := a.get(ctx, key)
		if err != nil {
			return lease.Lease{}, err
		}
		now := time.Now().UTC()
		if code == http.StatusNotFound {
			created := leaseObject{}
			created.Metadata.Name = leaseName(key)
			created.Metadata.Namespace = a.namespace
			created.Metadata.Labels = map[string]string{"app.kubernetes.io/name": "remilia"}
			created.Spec = leaseSpec{
				HolderIdentity:       a.owner,
				LeaseDurationSeconds: seconds,
				AcquireTime:          now.Format(time.RFC3339),
				RenewTime:            now.Format(time.RFC3339),
				LeaseTransitions:     1,
			}
			body, _ := jsonx.Marshal(created)
			code, err := a.do(ctx, http.MethodPost, a.collectionURL(), body, nil)
			if err != nil {
				return lease.Lease{}, err
			}
			if code == http.StatusConflict {
				continue
			}
			if code != http.StatusCreated {
				return lease.Lease{}, fmt.Errorf("k8slease: create status %d", code)
			}
			return lease.Lease{Key: key, Owner: a.owner, Epoch: 1, Expires: now.Add(ttl)}, nil
		}
		if code != http.StatusOK {
			return lease.Lease{}, fmt.Errorf("k8slease: get status %d", code)
		}
		if obj.Spec.HolderIdentity != "" && !expired(obj, now) {
			return lease.Lease{}, lease.ErrHeld
		}
		obj.Spec.HolderIdentity = a.owner
		obj.Spec.LeaseDurationSeconds = seconds
		obj.Spec.AcquireTime = now.Format(time.RFC3339)
		obj.Spec.RenewTime = now.Format(time.RFC3339)
		obj.Spec.LeaseTransitions++
		body, _ := jsonx.Marshal(obj)
		code, err = a.do(ctx, http.MethodPut, a.itemURL(key), body, nil)
		if err != nil {
			return lease.Lease{}, err
		}
		if code == http.StatusConflict {
			continue
		}
		if code != http.StatusOK {
			return lease.Lease{}, fmt.Errorf("k8slease: update status %d", code)
		}
		return lease.Lease{Key: key, Owner: a.owner, Epoch: uint64(obj.Spec.LeaseTransitions), Expires: now.Add(ttl)}, nil
	}
	return lease.Lease{}, lease.ErrHeld
}

const maxLeaseUpdateAttempts = 5

// Renew 续期；仅 owner/epoch 不匹配、对象不存在或已过期返回 lease.ErrStale。
// PUT 409（并发 Renew 或无关字段更新导致 resourceVersion 变化）会重新 GET
// 校验仍由当前 owner/epoch 持有后重试，避免把冲突误判为所有权丢失（#635）。
func (a *Assigner) Renew(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var lastConflict bool
	for range maxLeaseUpdateAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		obj, code, err := a.get(ctx, l.Key)
		if err != nil {
			return err
		}
		if code == http.StatusNotFound {
			return lease.ErrStale
		}
		if code != http.StatusOK {
			return fmt.Errorf("k8slease: renew get status %d", code)
		}
		if obj.Spec.HolderIdentity != l.Owner || uint64(obj.Spec.LeaseTransitions) != l.Epoch || expired(obj, time.Now().UTC()) {
			return lease.ErrStale
		}
		now := time.Now().UTC()
		obj.Spec.RenewTime = now.Format(time.RFC3339)
		body, _ := jsonx.Marshal(obj)
		code, err = a.do(ctx, http.MethodPut, a.itemURL(l.Key), body, nil)
		if err != nil {
			return err
		}
		if code == http.StatusConflict {
			lastConflict = true
			continue
		}
		if code != http.StatusOK {
			return fmt.Errorf("k8slease: renew status %d", code)
		}
		return nil
	}
	if lastConflict {
		return fmt.Errorf("k8slease: renew conflict after %d attempts", maxLeaseUpdateAttempts)
	}
	return lease.ErrStale
}

// Release 释放租约；仅 owner/epoch 不匹配、对象不存在或已过期返回 ErrStale。
// 409 冲突会重新 GET：若仍归当前 owner/epoch 则重试；若所有权已变化返回 ErrStale；
// 持续冲突返回可重试错误，确保 Drain 不把未确认的释放报告为成功（#635）。
func (a *Assigner) Release(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for range maxLeaseUpdateAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		obj, code, err := a.get(ctx, l.Key)
		if err != nil {
			return err
		}
		if code == http.StatusNotFound {
			return lease.ErrStale
		}
		if code != http.StatusOK {
			return fmt.Errorf("k8slease: release get status %d", code)
		}
		if obj.Spec.HolderIdentity != l.Owner || uint64(obj.Spec.LeaseTransitions) != l.Epoch || expired(obj, time.Now().UTC()) {
			return lease.ErrStale
		}
		obj.Spec.HolderIdentity = ""
		body, _ := jsonx.Marshal(obj)
		code, err = a.do(ctx, http.MethodPut, a.itemURL(l.Key), body, nil)
		if err != nil {
			return err
		}
		if code == http.StatusConflict {
			continue
		}
		if code != http.StatusOK {
			return fmt.Errorf("k8slease: release status %d", code)
		}
		return nil
	}
	return fmt.Errorf("k8slease: release conflict after %d attempts", maxLeaseUpdateAttempts)
}

// Watch 暂不支持，返回一个随 ctx 关闭的空 channel。
func (a *Assigner) Watch(ctx context.Context) (<-chan lease.Assignment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan lease.Assignment)
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch, nil
}

// Close 是 no-op。
func (a *Assigner) Close() error { return nil }

func expired(obj *leaseObject, now time.Time) bool {
	if obj.Spec.LeaseDurationSeconds <= 0 {
		return true
	}
	renew, err := time.Parse(time.RFC3339, obj.Spec.RenewTime)
	if err != nil {
		return true
	}
	return !now.Before(renew.Add(time.Duration(obj.Spec.LeaseDurationSeconds) * time.Second))
}
