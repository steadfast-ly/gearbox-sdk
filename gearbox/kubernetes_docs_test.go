package gearbox_test

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

const minimalCallJSON = `{"id":"11111111-1111-4111-8111-111111111111","state":"succeeded","charge":0,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"attempts":[]}`

func runGoProgram(t *testing.T, source string, env map[string]string) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	goMod := fmt.Sprintf("module snippet\n\ngo 1.26.0\n\nrequire github.com/steadfast-ly/gearbox-sdk v0.0.0\n\nreplace github.com/steadfast-ly/gearbox-sdk => %s\n", root)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "program"), ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=mod")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build documented program: %v\n%s\n%s", err, out, source)
	}
	run := exec.Command(filepath.Join(dir, "program"))
	overrides := make([]string, 0, len(env))
	for key, value := range env {
		overrides = append(overrides, key+"="+value)
	}
	run.Env = cleanGoEnv(overrides...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("run documented program: %v\n%s", err, out)
	}
	return string(out)
}

func TestKubernetesExampleProgramRuns(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	var auths []string
	var keys []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/v1/calls" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalCallJSON)
	}))
	defer server.Close()

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("token-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	source, err := os.ReadFile("../docs/examples/kubernetes/main.go")
	if err != nil {
		t.Fatal(err)
	}
	run := func(extra map[string]string) {
		t.Helper()
		env := map[string]string{
			"GBX_URL":        server.URL,
			"GBX_ALIAS":      "chat",
			"GBX_TOKEN_FILE": tokenFile,
			"GBX_CA_FILE":    caFile,
		}
		for key, value := range extra {
			env[key] = value
		}
		out := runGoProgram(t, string(source), env)
		if !strings.Contains(out, "charge: 0 micro-USD") {
			t.Fatalf("program output = %q, want the Call charge", out)
		}
	}
	run(nil)
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	gotAuths := append([]string(nil), auths...)
	gotKeys := append([]string(nil), keys...)
	requests, auths, keys = nil, nil, nil
	mu.Unlock()
	if len(gotRequests) != 1 || gotRequests[0] != "POST /v1/calls" {
		t.Fatalf("server requests = %v, want [POST /v1/calls]", gotRequests)
	}
	if len(gotAuths) != 1 || gotAuths[0] != "Bearer token-1" {
		t.Fatalf("server saw Authorization %v, want [Bearer token-1]", gotAuths)
	}
	if len(gotKeys) != 1 || gotKeys[0] == "" {
		t.Fatalf("server saw Idempotency-Key %v, want a generated key", gotKeys)
	}

	run(map[string]string{"GBX_IDEMPOTENCY_KEY": "persisted-key"})
	mu.Lock()
	gotKeys = append([]string(nil), keys...)
	mu.Unlock()
	if len(gotKeys) != 1 || gotKeys[0] != "persisted-key" {
		t.Fatalf("server saw Idempotency-Key %v, want [persisted-key]", gotKeys)
	}
}

func TestKubernetesExampleProgramCompiles(t *testing.T) {
	source, err := os.ReadFile("../docs/examples/kubernetes/main.go")
	if err != nil {
		t.Fatalf("read example program: %v", err)
	}
	compileWholeFile(t, 1, string(source))
}

func TestKubernetesCAAndTokenRotation(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"revision":"r1","structured_output":{"dialect":"json-schema-2020-12","repairs":{"min":0,"max":3,"default":1}},"models":[]}`)
	}))
	defer server.Close()

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("token-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	page, err := os.ReadFile("../docs/guides/kubernetes.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```go\\n(.*?)```").FindAllStringSubmatch(string(page), -1)
	if len(blocks) != 1 {
		t.Fatalf("kubernetes.md has %d Go blocks, want 1", len(blocks))
	}
	source := `package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"log"
	"net/http"
	"os"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

func main() {
` + blocks[0][1] + `	if _, err := client.Aliases(context.Background()); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("GBX_TOKEN_FILE"), []byte("token-2\n"), 0o644); err != nil {
		log.Fatal(err)
	}
	if _, err := client.Aliases(context.Background()); err != nil {
		log.Fatal(err)
	}
}
`
	runGoProgram(t, source, map[string]string{
		"GBX_URL":        server.URL,
		"GBX_TOKEN_FILE": tokenFile,
		"GBX_CA_FILE":    caFile,
	})

	mu.Lock()
	got := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer token-1", "Bearer token-2"}
	if len(got) != len(want) {
		t.Fatalf("server saw %d requests, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("request %d Authorization = %q, want %q", i+1, got[i], want[i])
		}
	}

	bad, err := gearbox.New(server.URL, gearbox.TokenFile(tokenFile), gearbox.WithTransport(&http.Transport{}), gearbox.WithRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Aliases(context.Background()); err == nil {
		t.Fatal("request without the CA bundle must fail certificate verification")
	}
	if strings.Contains(string(page), "InsecureSkipVerify") {
		t.Fatal("kubernetes.md must not disable certificate verification")
	}
	entries, err := os.ReadDir("../docs/examples/kubernetes")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join("../docs/examples/kubernetes", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "InsecureSkipVerify") {
			t.Fatalf("%s must not disable certificate verification", entry.Name())
		}
	}
}

type kubernetesJob struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec struct {
		BackoffLimit *int64 `yaml:"backoffLimit"`
		Template     struct {
			Metadata struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
			Spec struct {
				RestartPolicy      string `yaml:"restartPolicy"`
				ServiceAccountName string `yaml:"serviceAccountName"`
				Containers         []struct {
					Env []struct {
						Name  string `yaml:"name"`
						Value string `yaml:"value"`
					} `yaml:"env"`
					VolumeMounts []struct {
						Name      string `yaml:"name"`
						MountPath string `yaml:"mountPath"`
					} `yaml:"volumeMounts"`
				} `yaml:"containers"`
				Volumes []struct {
					Name      string `yaml:"name"`
					Projected *struct {
						Sources []struct {
							ServiceAccountToken *struct {
								Audience          string `yaml:"audience"`
								ExpirationSeconds *int64 `yaml:"expirationSeconds"`
								Path              string `yaml:"path"`
							} `yaml:"serviceAccountToken"`
						} `yaml:"sources"`
					} `yaml:"projected"`
					Secret *struct {
						SecretName string `yaml:"secretName"`
						Items      []struct {
							Key  string `yaml:"key"`
							Path string `yaml:"path"`
						} `yaml:"items"`
					} `yaml:"secret"`
				} `yaml:"volumes"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

type kubernetesNetworkPolicy struct {
	Metadata struct {
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec struct {
		PodSelector *struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		} `yaml:"podSelector"`
		Egress []struct {
			To []struct {
				NamespaceSelector *struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"namespaceSelector"`
			} `yaml:"to"`
			Ports []struct {
				Protocol string `yaml:"protocol"`
				Port     any    `yaml:"port"`
			} `yaml:"ports"`
		} `yaml:"egress"`
	} `yaml:"spec"`
}

func TestKubernetesExampleManifests(t *testing.T) {
	dir := "../docs/examples/kubernetes"
	read := func(name string, dst any) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := yaml.Unmarshal(data, dst); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
	}

	var sa struct {
		Metadata struct {
			Name      string `yaml:"name"`
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
	}
	read("serviceaccount.yaml", &sa)

	var dep kubernetesJob
	read("job.yaml", &dep)
	if dep.Kind != "Job" {
		t.Fatalf("example kind = %q, want Job", dep.Kind)
	}
	if dep.Spec.BackoffLimit == nil || *dep.Spec.BackoffLimit != 0 {
		t.Fatalf("Job backoffLimit = %v, want 0", dep.Spec.BackoffLimit)
	}
	if dep.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Fatalf("Job restartPolicy = %q, want Never", dep.Spec.Template.Spec.RestartPolicy)
	}

	if sa.Metadata.Name != dep.Spec.Template.Spec.ServiceAccountName {
		t.Fatalf("ServiceAccount name %q does not match deployment serviceAccountName %q", sa.Metadata.Name, dep.Spec.Template.Spec.ServiceAccountName)
	}
	if sa.Metadata.Namespace != dep.Metadata.Namespace {
		t.Fatalf("ServiceAccount namespace %q does not match job namespace %q", sa.Metadata.Namespace, dep.Metadata.Namespace)
	}

	if len(dep.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("job has %d containers, want 1", len(dep.Spec.Template.Spec.Containers))
	}
	container := dep.Spec.Template.Spec.Containers[0]
	env := make(map[string]string, len(container.Env))
	for _, e := range container.Env {
		env[e.Name] = e.Value
	}

	if got := env["GBX_URL"]; !strings.Contains(got, "<gearbox-service>:<port>") {
		t.Fatalf("GBX_URL = %q, want the in-cluster placeholder <gearbox-service>:<port>", got)
	}
	if got := env["GBX_ALIAS"]; got != "<alias>" {
		t.Fatalf("GBX_ALIAS = %q, want placeholder <alias>", got)
	}
	if got := env["GBX_IDEMPOTENCY_KEY"]; got != "<unit-of-work-key>" {
		t.Fatalf("GBX_IDEMPOTENCY_KEY = %q, want placeholder <unit-of-work-key>", got)
	}

	var tokenVolumeName string
	var tokenPath string
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Projected == nil {
			continue
		}
		for _, source := range v.Projected.Sources {
			if source.ServiceAccountToken == nil {
				continue
			}
			token := source.ServiceAccountToken
			if token.Audience != "gearbox.<instance>" {
				t.Fatalf("projected token audience = %q, want %q", token.Audience, "gearbox.<instance>")
			}
			if token.ExpirationSeconds == nil || *token.ExpirationSeconds <= 0 {
				t.Fatalf("projected token expirationSeconds = %v, want a positive value", token.ExpirationSeconds)
			}
			tokenVolumeName = v.Name
			tokenPath = token.Path
		}
	}
	if tokenVolumeName == "" {
		t.Fatal("job has no projected ServiceAccount token volume")
	}

	mountPath := func(volume string) (string, bool) {
		for _, m := range container.VolumeMounts {
			if m.Name == volume {
				return m.MountPath, true
			}
		}
		return "", false
	}

	tokenMount, ok := mountPath(tokenVolumeName)
	if !ok {
		t.Fatalf("container does not mount the projected token volume %q", tokenVolumeName)
	}
	wantTokenFile := filepath.Join(tokenMount, tokenPath)
	if env["GBX_TOKEN_FILE"] != wantTokenFile {
		t.Fatalf("GBX_TOKEN_FILE = %q, want %q (mount path plus projected path)", env["GBX_TOKEN_FILE"], wantTokenFile)
	}

	var caVolumeName string
	var caItemPath string
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Secret == nil {
			continue
		}
		caVolumeName = v.Name
		for _, item := range v.Secret.Items {
			if item.Key == "ca.crt" {
				caItemPath = item.Path
			}
		}
	}
	if caVolumeName == "" {
		t.Fatal("job has no CA secret volume")
	}
	caMount, ok := mountPath(caVolumeName)
	if !ok {
		t.Fatalf("container does not mount the CA volume %q", caVolumeName)
	}
	if filepath.Dir(env["GBX_CA_FILE"]) != caMount {
		t.Fatalf("GBX_CA_FILE directory = %q, want CA mount path %q", filepath.Dir(env["GBX_CA_FILE"]), caMount)
	}
	if caItemPath != "" && filepath.Base(env["GBX_CA_FILE"]) != caItemPath {
		t.Fatalf("GBX_CA_FILE base = %q, want CA item path %q", filepath.Base(env["GBX_CA_FILE"]), caItemPath)
	}

	var policy kubernetesNetworkPolicy
	read("networkpolicy-egress.yaml", &policy)
	if policy.Metadata.Namespace != dep.Metadata.Namespace {
		t.Fatalf("egress policy namespace %q does not match job namespace %q", policy.Metadata.Namespace, dep.Metadata.Namespace)
	}
	if policy.Spec.PodSelector == nil || len(policy.Spec.PodSelector.MatchLabels) == 0 {
		t.Fatal("egress NetworkPolicy has no podSelector.matchLabels")
	}
	for key, value := range policy.Spec.PodSelector.MatchLabels {
		if dep.Spec.Template.Metadata.Labels[key] != value {
			t.Fatalf("egress NetworkPolicy podSelector %s=%q does not match job label %q", key, value, dep.Spec.Template.Metadata.Labels[key])
		}
	}
	allowed := false
	for _, rule := range policy.Spec.Egress {
		for _, peer := range rule.To {
			if peer.NamespaceSelector == nil {
				continue
			}
			if peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "<gearbox-namespace>" {
				continue
			}
			for _, p := range rule.Ports {
				if p.Protocol != "TCP" {
					continue
				}
				port := fmt.Sprint(p.Port)
				if port == "<port>" {
					t.Fatal("egress NetworkPolicy uses the Service port placeholder <port>; use <instance-pod-port>")
				}
				if port == "<instance-pod-port>" {
					allowed = true
				}
			}
		}
	}
	if !allowed {
		t.Fatal("egress NetworkPolicy does not allow TCP <instance-pod-port> to the Gearbox namespace")
	}
}

func TestKubernetesGuideYAMLMatchesExamples(t *testing.T) {
	page, err := os.ReadFile("../docs/guides/kubernetes.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```yaml title=\"([^\"]+)\"\\n(.*?)```").FindAllStringSubmatch(string(page), -1)
	if len(blocks) == 0 {
		t.Fatal("kubernetes.md has no titled YAML blocks")
	}
	seen := make(map[string]bool)
	for _, block := range blocks {
		name, content := block[1], block[2]
		if name == "projected-token" {
			checkProjectedTokenExcerpt(t, content)
			seen[name] = true
			continue
		}
		seen[name] = true
		want, err := os.ReadFile(filepath.Join("../docs/examples/kubernetes", name))
		if err != nil {
			t.Fatalf("read example %s: %v", name, err)
		}
		if content != string(want) {
			t.Fatalf("guide block %s differs from docs/examples/kubernetes/%s", name, name)
		}
	}
	for _, name := range []string{"serviceaccount.yaml", "job.yaml", "networkpolicy-egress.yaml", "projected-token"} {
		if !seen[name] {
			t.Fatalf("kubernetes.md does not include %s", name)
		}
	}
}

func checkProjectedTokenExcerpt(t *testing.T, content string) {
	t.Helper()
	var excerpt []struct {
		Name      string `yaml:"name"`
		Projected *struct {
			Sources []struct {
				ServiceAccountToken *struct {
					Audience          string `yaml:"audience"`
					ExpirationSeconds int64  `yaml:"expirationSeconds"`
					Path              string `yaml:"path"`
				} `yaml:"serviceAccountToken"`
			} `yaml:"sources"`
		} `yaml:"projected"`
	}
	if err := yaml.Unmarshal([]byte(content), &excerpt); err != nil {
		t.Fatalf("parse projected-token excerpt: %v", err)
	}
	if len(excerpt) != 1 || excerpt[0].Projected == nil || len(excerpt[0].Projected.Sources) != 1 || excerpt[0].Projected.Sources[0].ServiceAccountToken == nil {
		t.Fatal("projected-token excerpt must be one projected volume with one serviceAccountToken source")
	}
	got := excerpt[0].Projected.Sources[0].ServiceAccountToken
	data, err := os.ReadFile("../docs/examples/kubernetes/job.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var dep kubernetesJob
	if err := yaml.Unmarshal(data, &dep); err != nil {
		t.Fatal(err)
	}
	for _, volume := range dep.Spec.Template.Spec.Volumes {
		if volume.Name != excerpt[0].Name || volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.ServiceAccountToken == nil {
				continue
			}
			want := source.ServiceAccountToken
			if got.Audience != want.Audience || got.Path != want.Path || want.ExpirationSeconds == nil || got.ExpirationSeconds != *want.ExpirationSeconds {
				t.Fatalf("projected-token excerpt %+v does not match job.yaml serviceAccountToken %+v", *got, *want)
			}
			return
		}
	}
	t.Fatalf("job.yaml has no projected volume %q", excerpt[0].Name)
}
