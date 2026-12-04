package selfupgrade

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func signed(t *testing.T, version string) (Instruction, string) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	digest := strings.Repeat("c", 64)
	in := Instruction{Action: "upgrade", JobID: "j1", TargetVersion: version, OS: "linux", Arch: "multi",
		SHA256: digest, URL: ImageRepo + "@sha256:" + digest}
	in.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, in.Canonical()))
	return in, base64.StdEncoding.EncodeToString(pub)
}

func TestCheckRejectsTampering(t *testing.T) {
	good, key := signed(t, "0.3.3")
	if err := good.Check([]string{key}); err != nil {
		t.Fatalf("signed instruction rejected: %v", err)
	}
	for name, mut := range map[string]func(*Instruction){
		"other image":    func(i *Instruction) { i.URL = "ghcr.io/evil/issuer@sha256:" + i.SHA256 },
		"tag not digest": func(i *Instruction) { i.URL = ImageRepo + ":latest" },
		"digest swapped": func(i *Instruction) { i.SHA256 = strings.Repeat("d", 64); i.URL = ImageRepo + "@sha256:" + i.SHA256 },
		"version bumped": func(i *Instruction) { i.TargetVersion = "0.3.9" },
		"below floor":    func(i *Instruction) { i.TargetVersion = "0.3.1" },
	} {
		in := good
		mut(&in)
		if err := in.Check([]string{key}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := good.Check(nil); err == nil {
		t.Error("accepted with no trusted keys")
	}
}

func deployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "certforge-issuer", Namespace: "certforge-system"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "controller", Image: ImageRepo + ":0.3.2"}},
		}}},
	}
}

func TestPollUpgradesThenRollsBack(t *testing.T) {
	in, key := signed(t, "0.3.3")
	var mu sync.Mutex
	next := []any{in, Instruction{Action: "rollback", JobID: "j1"}}
	var reports []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/v1/agent/upgrade-status" {
			var m map[string]string
			json.NewDecoder(r.Body).Decode(&m)
			reports = append(reports, m)
			w.WriteHeader(204)
			return
		}
		if len(next) == 0 {
			w.WriteHeader(204)
			return
		}
		json.NewEncoder(w).Encode(next[0])
		next = next[1:]
	}))
	defer srv.Close()

	s := runtime.NewScheme()
	clientgoscheme.AddToScheme(s)
	k8s := fake.NewClientBuilder().WithScheme(s).WithObjects(deployment()).Build()
	u := &Upgrader{Endpoint: srv.URL, HTTP: srv.Client(), K8s: k8s, Namespace: "certforge-system",
		Deployment: "certforge-issuer", Container: "controller", Version: "v0.3.2", Keys: []string{key}}
	if u.Ready(nil) == nil {
		t.Fatal("ready before reaching CertGov")
	}
	ctx := context.Background()
	get := func() *appsv1.Deployment {
		var d appsv1.Deployment
		k8s.Get(ctx, types.NamespacedName{Namespace: "certforge-system", Name: "certforge-issuer"}, &d)
		return &d
	}

	if err := u.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if u.Ready(nil) != nil {
		t.Fatal("not ready after reaching CertGov")
	}
	d := get()
	if img := d.Spec.Template.Spec.Containers[0].Image; img != in.URL {
		t.Fatalf("image after upgrade = %s", img)
	}
	if d.Annotations[PreviousImageAnnotation] != ImageRepo+":0.3.2" {
		t.Fatalf("previous image not recorded: %v", d.Annotations)
	}

	if err := u.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if img := get().Spec.Template.Spec.Containers[0].Image; img != ImageRepo+":0.3.2" {
		t.Fatalf("image after rollback = %s", img)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 2 || reports[0]["status"] != "applying" || reports[1]["status"] != "rolled_back" || reports[0]["job_id"] != "j1" {
		t.Fatalf("reports = %v", reports)
	}
}
