// Package selfupgrade lets the controller move its own Deployment to a newer
// signed image when CertGov asks (Helm: selfUpgrade.enabled=true).
//
// It polls CertGov over the Issuer's mTLS credentials, independent of leader
// election, so a new pod that has not become leader can still prove it
// reaches CertGov; until it does, its readiness check fails and Kubernetes
// keeps the old pod serving. A build is applied only if its manifest is
// signed by a key compiled in here; CertGov cannot point the Deployment at an
// arbitrary image.
package selfupgrade

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// TrustedKeys are the base64 Ed25519 keys that sign CertGov agent and Issuer
// builds (the same key certgov-agent trusts).
var TrustedKeys = []string{
	"QEuoqF0gzP7pgTwUFhOGTpm9KrkoC6n854r9za0uJI0=", // AGENT_RELEASE_SIGNING_KEY, created 2026-12-04
}

// SecurityFloor is the oldest version this controller will move to.
const SecurityFloor = "0.3.2"

// ImageRepo is the only image the controller will run.
const ImageRepo = "ghcr.io/certforge-llc/certforge-issuer"

// PreviousImageAnnotation records the image before an upgrade, for rollback.
const PreviousImageAnnotation = "certgov.app/previous-image"

// Instruction is CertGov's answer to GET /api/v1/agent/upgrade.
type Instruction struct {
	Action           string `json:"action"` // upgrade | rollback
	JobID            string `json:"job_id"`
	TargetVersion    string `json:"target_version"`
	URL              string `json:"url"` // image@sha256:<digest>
	SHA256           string `json:"sha256"`
	Signature        string `json:"signature"`
	MinServerVersion string `json:"min_server_version"`
	OS               string `json:"os"`
	Arch             string `json:"arch"`
}

// Canonical is the signed manifest, byte for byte the format certgov-agent
// builds use ("arch=multi" for a multi-arch image).
func (in Instruction) Canonical() []byte {
	return []byte(fmt.Sprintf("certgov-agent-build v1\nversion=%s\nos=%s\narch=%s\nsha256=%s\nmin_server_version=%s\n",
		in.TargetVersion, in.OS, in.Arch, strings.ToLower(in.SHA256), in.MinServerVersion))
}

// Check verifies an upgrade instruction before anything is changed.
func (in Instruction) Check(keys []string) error {
	if in.TargetVersion == "" || in.SHA256 == "" || in.Signature == "" {
		return errors.New("upgrade is missing version, digest or signature")
	}
	if in.OS != "linux" || in.Arch != "multi" {
		return fmt.Errorf("build is for %s/%s, not the Issuer image", in.OS, in.Arch)
	}
	if len(in.SHA256) != 64 || strings.Trim(strings.ToLower(in.SHA256), "0123456789abcdef") != "" {
		return errors.New("digest must be 64 hex characters")
	}
	if in.URL != ImageRepo+"@sha256:"+strings.ToLower(in.SHA256) {
		return fmt.Errorf("image %q is not %s at the signed digest", in.URL, ImageRepo)
	}
	if cmpVersion(in.TargetVersion, SecurityFloor) < 0 {
		return fmt.Errorf("version %s is below the security floor %s", in.TargetVersion, SecurityFloor)
	}
	sig, err := base64.StdEncoding.DecodeString(in.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("signature is malformed")
	}
	for _, k := range keys {
		pub, err := base64.StdEncoding.DecodeString(k)
		if err == nil && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, in.Canonical(), sig) {
			return nil
		}
	}
	return errors.New("signature does not match any trusted CertGov release key")
}

func cmpVersion(a, b string) int {
	parse := func(v string) [3]int {
		var out [3]int
		for i, p := range strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3) {
			out[i], _ = strconv.Atoi(p)
		}
		return out
	}
	pa, pb := parse(a), parse(b)
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Upgrader is a controller-runtime Runnable that polls CertGov.
type Upgrader struct {
	Endpoint   string // https://host:port of the mTLS API
	HTTP       *http.Client
	K8s        client.Client
	Namespace  string
	Deployment string
	Container  string
	Version    string
	Interval   time.Duration
	Keys       []string

	reached atomic.Bool
}

// FromEnv builds an Upgrader from the environment the Helm chart sets, or
// returns nil when self-upgrade is off.
func FromEnv(k8s client.Client, version string) (*Upgrader, error) {
	if os.Getenv("CERTGOV_SELF_UPGRADE") != "true" {
		return nil, nil
	}
	dir := os.Getenv("CERTGOV_MTLS_DIR")
	if dir == "" {
		dir = "/var/run/secrets/certforge-mtls"
	}
	read := func(name string) []byte { b, _ := os.ReadFile(filepath.Join(dir, name)); return b }
	cert, err := tls.X509KeyPair(read("client.crt"), read("client.key"))
	if err != nil {
		return nil, fmt.Errorf("self-upgrade needs the mTLS Secret mounted at %s: %w", dir, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(read("server.crt")) {
		return nil, fmt.Errorf("self-upgrade: no server.crt in %s", dir)
	}
	endpoint := os.Getenv("CERTGOV_MTLS_ENDPOINT")
	if endpoint == "" || strings.HasSuffix(endpoint, "://:8443") {
		host := strings.TrimSpace(string(read("mtls_host")))
		port := strings.TrimSpace(string(read("mtls_port")))
		if port == "" {
			port = "8443"
		}
		if host == "" {
			return nil, errors.New("self-upgrade: set certforge.mtlsHost in the Helm values")
		}
		endpoint = "https://" + host + ":" + port
	}
	u := &Upgrader{
		Endpoint: strings.TrimRight(endpoint, "/"),
		HTTP: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
		K8s: k8s, Namespace: os.Getenv("POD_NAMESPACE"), Deployment: os.Getenv("DEPLOYMENT_NAME"),
		Container: os.Getenv("CONTAINER_NAME"), Version: version, Interval: time.Minute, Keys: TrustedKeys,
	}
	if u.Namespace == "" || u.Deployment == "" {
		return nil, errors.New("self-upgrade needs POD_NAMESPACE and DEPLOYMENT_NAME")
	}
	if u.Container == "" {
		u.Container = "controller"
	}
	return u, nil
}

// NeedLeaderElection: every pod polls, so a new pod can become ready.
func (u *Upgrader) NeedLeaderElection() bool { return false }

// Ready is a readiness check: the pod has reached CertGov at least once.
func (u *Upgrader) Ready(_ *http.Request) error {
	if u.reached.Load() {
		return nil
	}
	return errors.New("has not reached CertGov yet")
}

// Start polls until ctx ends.
func (u *Upgrader) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("self-upgrade")
	logger.Info("self-upgrade on", "endpoint", u.Endpoint, "deployment", u.Namespace+"/"+u.Deployment)
	t := time.NewTicker(u.Interval)
	defer t.Stop()
	for {
		if err := u.PollOnce(ctx); err != nil {
			logger.Error(err, "self-upgrade poll")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// PollOnce asks CertGov for an instruction and carries it out.
func (u *Upgrader) PollOnce(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.Endpoint+"/api/v1/agent/upgrade", nil)
	req.Header.Set("X-Agent-Version", u.Version)
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		u.reached.Store(true)
		return nil
	case http.StatusOK:
		u.reached.Store(true)
	default:
		return fmt.Errorf("CertGov answered %d", resp.StatusCode)
	}
	var in Instruction
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&in); err != nil {
		return fmt.Errorf("decode instruction: %w", err)
	}
	switch in.Action {
	case "upgrade":
		if err := in.Check(u.Keys); err != nil {
			u.report(ctx, in.JobID, "failed", err.Error())
			return err
		}
		if err := u.setImage(ctx, in.URL, true); err != nil {
			u.report(ctx, in.JobID, "failed", err.Error())
			return err
		}
		u.report(ctx, in.JobID, "applying", "Deployment moved to "+in.TargetVersion+"; waiting for the new pod")
	case "rollback":
		if err := u.rollback(ctx); err != nil {
			u.report(ctx, in.JobID, "failed", "rollback: "+err.Error())
			return err
		}
		u.report(ctx, in.JobID, "rolled_back", "previous image restored")
	default:
		return fmt.Errorf("unknown action %q", in.Action)
	}
	return nil
}

// setImage points the controller container at image, remembering the old one.
func (u *Upgrader) setImage(ctx context.Context, image string, remember bool) error {
	var d appsv1.Deployment
	if err := u.K8s.Get(ctx, types.NamespacedName{Namespace: u.Namespace, Name: u.Deployment}, &d); err != nil {
		return fmt.Errorf("read own Deployment: %w", err)
	}
	idx := -1
	for i, c := range d.Spec.Template.Spec.Containers {
		if c.Name == u.Container {
			idx = i
		}
	}
	if idx < 0 {
		return fmt.Errorf("container %q not in Deployment %s", u.Container, u.Deployment)
	}
	old := d.Spec.Template.Spec.Containers[idx].Image
	if old == image {
		return nil
	}
	patch := client.MergeFrom(d.DeepCopy())
	if remember {
		if d.Annotations == nil {
			d.Annotations = map[string]string{}
		}
		d.Annotations[PreviousImageAnnotation] = old
	}
	d.Spec.Template.Spec.Containers[idx].Image = image
	return u.K8s.Patch(ctx, &d, patch)
}

func (u *Upgrader) rollback(ctx context.Context) error {
	var d appsv1.Deployment
	if err := u.K8s.Get(ctx, types.NamespacedName{Namespace: u.Namespace, Name: u.Deployment}, &d); err != nil {
		return fmt.Errorf("read own Deployment: %w", err)
	}
	prev := d.Annotations[PreviousImageAnnotation]
	if prev == "" {
		return errors.New("no previous image recorded")
	}
	return u.setImage(ctx, prev, false)
}

func (u *Upgrader) report(ctx context.Context, jobID, status, message string) {
	body, _ := json.Marshal(map[string]string{"job_id": jobID, "status": status, "version": u.Version, "message": message})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u.Endpoint+"/api/v1/agent/upgrade-status", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Version", u.Version)
	if resp, err := u.HTTP.Do(req); err == nil {
		resp.Body.Close()
	}
}
