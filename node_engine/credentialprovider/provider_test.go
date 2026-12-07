package credentialprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/config"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake provider: run with
// FAKE_PROVIDER=1 it reads stdin to EOF like ocm-agent does, records it and
// answers as the FAKE_PROVIDER_* variables say.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_PROVIDER") == "1" {
		os.Exit(fakeProvider())
	}
	os.Exit(m.Run())
}

func fakeProvider() int {
	req, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read stdin:", err)
		return 3
	}
	if f := os.Getenv("FAKE_PROVIDER_REQUEST_FILE"); f != "" {
		_ = os.WriteFile(f, req, 0o600)
	}
	if f := os.Getenv("FAKE_PROVIDER_COUNT_FILE"); f != "" {
		fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fh.WriteString("x")
			_ = fh.Close()
		}
	}
	if d, err := time.ParseDuration(os.Getenv("FAKE_PROVIDER_SLEEP")); err == nil {
		time.Sleep(d)
	}
	fmt.Fprint(os.Stdout, os.Getenv("FAKE_PROVIDER_STDOUT"))
	fmt.Fprint(os.Stderr, os.Getenv("FAKE_PROVIDER_STDERR"))
	code, _ := strconv.Atoi(os.Getenv("FAKE_PROVIDER_EXIT"))
	return code
}

// fakeProviderConfig points a provider entry at the test binary and sets
// the variables the fake reads. It returns the file the request lands in.
func fakeProviderConfig(t *testing.T, apiVersion, stdout, stderr string, exit int) (config.ImageCredentialProvider, string) {
	t.Helper()
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	reqFile := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("FAKE_PROVIDER", "1")
	t.Setenv("FAKE_PROVIDER_REQUEST_FILE", reqFile)
	t.Setenv("FAKE_PROVIDER_STDOUT", stdout)
	t.Setenv("FAKE_PROVIDER_STDERR", stderr)
	t.Setenv("FAKE_PROVIDER_EXIT", strconv.Itoa(exit))
	t.Setenv("FAKE_PROVIDER_SLEEP", "")
	t.Setenv("FAKE_PROVIDER_COUNT_FILE", "")
	return config.ImageCredentialProvider{
		Name:        "fake",
		Path:        self,
		Args:        []string{"image-credential", "--state-dir", "/nonexistent"},
		APIVersion:  apiVersion,
		MatchImages: []string{"registry.example.com"},
	}, reqFile
}

func jsonKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not a JSON object: %v", err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var testTarget = Target{
	Image:      "registry.example.com/team/app:1.0",
	JobName:    "app.ns.svc.ns",
	Instance:   0,
	WorkerID:   "worker-1",
	JobID:      "6650f0c2",
	PullSecret: "registry-login",
}

func TestEncodeRequestOakestra(t *testing.T) {
	raw, err := encodeRequest(OakestraAPIVersion, testTarget)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"apiVersion", "image", "instance", "jobName", "kind", "workerId"}
	if got := jsonKeys(t, raw); !reflect.DeepEqual(got, want) {
		t.Fatalf("request keys = %v, want %v", got, want)
	}
	var req oakestraRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	wantReq := oakestraRequest{
		APIVersion: OakestraAPIVersion, Kind: "CredentialProviderRequest",
		Image: testTarget.Image, JobName: testTarget.JobName, Instance: 0, WorkerID: "worker-1",
	}
	if req != wantReq {
		t.Fatalf("request = %+v, want %+v", req, wantReq)
	}
	// instance 0 is sent, not left out.
	if !strings.Contains(string(raw), `"instance":0`) {
		t.Fatalf("request %s has no instance 0", raw)
	}
}

func TestEncodeRequestKubelet(t *testing.T) {
	raw, err := encodeRequest(KubeletAPIVersion, testTarget)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"apiVersion", "image", "kind"}
	if got := jsonKeys(t, raw); !reflect.DeepEqual(got, want) {
		t.Fatalf("request keys = %v, want %v", got, want)
	}
	if !strings.Contains(string(raw), `"image":"registry.example.com/team/app:1.0"`) {
		t.Fatalf("request %s does not carry the image unchanged", raw)
	}
}

func TestEncodeRequestKeepsImageByteForByte(t *testing.T) {
	target := testTarget
	target.Image = "Registry.Example.com/Team/App:1.0@sha256:0123"
	raw, err := encodeRequest(OakestraAPIVersion, target)
	if err != nil {
		t.Fatal(err)
	}
	var req oakestraRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	if req.Image != target.Image {
		t.Fatalf("image = %q, want %q", req.Image, target.Image)
	}
}

func TestDecodeResponse(t *testing.T) {
	const image = "registry.example.com/team/app:1.0"
	exp := time.Date(2026, 12, 4, 20, 28, 22, 0, time.UTC)
	cases := []struct {
		name       string
		apiVersion string
		image      string
		body       string
		want       Credential
		wantCache  time.Duration
		wantErr    string
	}{
		{
			name:       "oakestra token",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheKeyType":"Image","cacheDuration":"4m29s",
				"auth":{"registry.example.com":{"registryToken":"tok","repository":"team/app","expiresAt":"2026-12-04T20:28:22Z"}}}`,
			want:      Credential{Host: "registry.example.com", RegistryToken: "tok", Repository: "team/app", ExpiresAt: exp},
			wantCache: 4*time.Minute + 29*time.Second,
		},
		{
			name:       "oakestra password",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheKeyType":"Image","cacheDuration":"0s",
				"auth":{"registry.example.com":{"username":"robot","password":"pw"}}}`,
			want: Credential{Host: "registry.example.com", Username: "robot", Password: "pw"},
		},
		{
			name:       "docker hub key",
			apiVersion: OakestraAPIVersion,
			image:      "acme/app:1.0",
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheDuration":"1m",
				"auth":{"docker.io":{"registryToken":"tok"}}}`,
			want:      Credential{Host: "docker.io", RegistryToken: "tok"},
			wantCache: time.Minute,
		},
		{
			name:       "kubelet glob key",
			apiVersion: KubeletAPIVersion,
			image:      "123.dkr.ecr.eu-central-1.amazonaws.com/app:1",
			body: `{"apiVersion":"credentialprovider.kubelet.k8s.io/v1","kind":"CredentialProviderResponse","cacheKeyType":"Registry","cacheDuration":"12h",
				"auth":{"*.dkr.ecr.*.amazonaws.com":{"username":"AWS","password":"pw"},"other.example.com":{"username":"x","password":"y"}}}`,
			want:      Credential{Host: "123.dkr.ecr.eu-central-1.amazonaws.com", Username: "AWS", Password: "pw"},
			wantCache: 12 * time.Hour,
		},
		{
			name:       "kubelet no cacheDuration",
			apiVersion: KubeletAPIVersion,
			body: `{"apiVersion":"credentialprovider.kubelet.k8s.io/v1","kind":"CredentialProviderResponse",
				"auth":{"registry.example.com":{"username":"u","password":"p"}}}`,
			want: Credential{Host: "registry.example.com", Username: "u", Password: "p"},
		},
		{
			name:       "kubelet rejects token",
			apiVersion: KubeletAPIVersion,
			body: `{"apiVersion":"credentialprovider.kubelet.k8s.io/v1","kind":"CredentialProviderResponse",
				"auth":{"registry.example.com":{"registryToken":"tok"}}}`,
			wantErr: "registryToken is not part of",
		},
		{
			name:       "empty auth",
			apiVersion: OakestraAPIVersion,
			body:       `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheDuration":"0s","auth":{}}`,
			wantErr:    ErrNoCredential.Error(),
		},
		{
			name:       "two entries from the oakestra provider",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse",
				"auth":{"registry.example.com":{"registryToken":"a"},"other.example.com":{"registryToken":"b"}}}`,
			wantErr: "2 auth entries",
		},
		{
			name:       "entry for another registry",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse",
				"auth":{"other.example.com":{"registryToken":"secret-token"}}}`,
			wantErr: "no auth entry of the response covers the image",
		},
		{
			name:       "wrong apiVersion",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.kubelet.k8s.io/v1","kind":"CredentialProviderResponse",
				"auth":{"registry.example.com":{"username":"u","password":"p"}}}`,
			wantErr: "must have apiVersion",
		},
		{
			name:       "token and password",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse",
				"auth":{"registry.example.com":{"registryToken":"t","username":"u","password":"p"}}}`,
			wantErr: "both a registryToken and a password",
		},
		{
			name:       "username without password",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse",
				"auth":{"registry.example.com":{"username":"u"}}}`,
			wantErr: "needs a username and a password",
		},
		{
			name:       "bad cacheDuration",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheDuration":"soon",
				"auth":{"registry.example.com":{"registryToken":"t"}}}`,
			wantErr: "invalid cacheDuration",
		},
		{
			name:       "negative cacheDuration",
			apiVersion: OakestraAPIVersion,
			body: `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheDuration":"-5s",
				"auth":{"registry.example.com":{"registryToken":"t"}}}`,
			want: Credential{Host: "registry.example.com", RegistryToken: "t"},
		},
		{
			name:       "not JSON",
			apiVersion: OakestraAPIVersion,
			body:       `{"auth": secret-token`,
			wantErr:    "not valid JSON",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img := c.image
			if img == "" {
				img = image
			}
			got, cache, err := decodeResponse(c.apiVersion, img, []byte(c.body))
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, c.wantErr)
				}
				if strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "tok") {
					t.Fatalf("error %q quotes the response", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("credential = %#v, want %#v (fields: %q %q %q)", got, c.want, got.Host, got.Username, got.RegistryToken)
			}
			if cache != c.wantCache {
				t.Fatalf("cache = %v, want %v", cache, c.wantCache)
			}
		})
	}
}

func TestCredentialFormatsRedacted(t *testing.T) {
	creds := []Credential{
		{Host: "registry.example.com", RegistryToken: "very-secret-token"},
		{Host: "registry.example.com", Username: "robot", Password: "very-secret-password"},
	}
	for _, c := range creds {
		for _, verb := range []string{"%v", "%+v", "%s", "%#v"} {
			out := fmt.Sprintf(verb, c)
			if strings.Contains(out, "very-secret") || strings.Contains(out, "robot") {
				t.Errorf("Sprintf(%q) = %q leaks the credential", verb, out)
			}
		}
	}
}

func TestRunProviderSuccess(t *testing.T) {
	stdout := `{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheKeyType":"Image","cacheDuration":"0s",
		"auth":{"registry.example.com":{"registryToken":"tok","repository":"team/app"}}}`
	p, reqFile := fakeProviderConfig(t, OakestraAPIVersion, stdout, "", 0)
	k, errs := NewKeyring([]config.ImageCredentialProvider{p})
	if len(errs) != 0 {
		t.Fatal(errs)
	}

	cred, err := k.Lookup(context.Background(), testTarget)
	if err != nil {
		t.Fatalf("Lookup() = %v", err)
	}
	if cred.RegistryToken != "tok" || cred.Host != "registry.example.com" {
		t.Fatalf("credential = %#v (token %q)", cred, cred.RegistryToken)
	}
	// The fake only answers after reading stdin to EOF, so getting here
	// shows stdin was closed; the request it read must be the exact one.
	got, err := os.ReadFile(reqFile)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := encodeRequest(OakestraAPIVersion, testTarget)
	if string(got) != string(want) {
		t.Fatalf("provider read %s, want %s", got, want)
	}
}

func TestRunProviderNonZeroExit(t *testing.T) {
	p, _ := fakeProviderConfig(t, OakestraAPIVersion,
		`{"auth":{"registry.example.com":{"registryToken":"leaked-token"}}}`,
		"debug: starting\n\n  the server refused the request; the reason is in its audit log  \n\n", 1)
	k, _ := NewKeyring([]config.ImageCredentialProvider{p})

	_, err := k.Lookup(context.Background(), testTarget)
	if !errors.Is(err, ErrProviderFailed) {
		t.Fatalf("err = %v, want ErrProviderFailed", err)
	}
	want := `provider "fake" exited with code 1: the server refused the request; the reason is in its audit log`
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, want it to contain %q", err, want)
	}
	if strings.Contains(err.Error(), "leaked-token") || strings.Contains(err.Error(), "debug: starting") {
		t.Fatalf("err = %q carries stdout or more than one stderr line", err)
	}
}

func TestRunProviderEmptyAuthFails(t *testing.T) {
	p, _ := fakeProviderConfig(t, OakestraAPIVersion,
		`{"apiVersion":"credentialprovider.oakestra.io/v1","kind":"CredentialProviderResponse","cacheKeyType":"Image","cacheDuration":"0s","auth":{}}`, "", 0)
	k, _ := NewKeyring([]config.ImageCredentialProvider{p})

	_, err := k.Lookup(context.Background(), testTarget)
	if !errors.Is(err, ErrNoCredential) || !errors.Is(err, ErrProviderFailed) {
		t.Fatalf("err = %v, want ErrNoCredential and ErrProviderFailed", err)
	}
}

func TestRunProviderTimeout(t *testing.T) {
	old := providerTimeout
	providerTimeout = 300 * time.Millisecond
	t.Cleanup(func() { providerTimeout = old })

	p, _ := fakeProviderConfig(t, OakestraAPIVersion, "{}", "", 0)
	t.Setenv("FAKE_PROVIDER_SLEEP", "10s")
	k, _ := NewKeyring([]config.ImageCredentialProvider{p})

	start := time.Now()
	_, err := k.Lookup(context.Background(), testTarget)
	if !errors.Is(err, ErrProviderFailed) || !strings.Contains(err.Error(), "gave no answer within") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Lookup() took %v after the deadline", elapsed)
	}
}

func TestRunProviderMissingBinary(t *testing.T) {
	p := config.ImageCredentialProvider{
		Name: "missing", Path: "/nonexistent/provider", APIVersion: OakestraAPIVersion,
		MatchImages: []string{"registry.example.com"},
	}
	k, _ := NewKeyring([]config.ImageCredentialProvider{p})
	_, err := k.Lookup(context.Background(), testTarget)
	if !errors.Is(err, ErrProviderFailed) || !strings.Contains(err.Error(), "could not be run") {
		t.Fatalf("err = %v, want a run failure", err)
	}
}

func TestReasonLine(t *testing.T) {
	cases := map[string]string{
		"":                       "no reason given on stderr",
		"\n \n":                  "no reason given on stderr",
		"one line\n":             "one line",
		"first\nsecond\n\n":      "second",
		"bell\a and \x1b[31mred": "bell and [31mred",
		strings.Repeat("x", 300): strings.Repeat("x", maxReasonLen) + "...",
	}
	for in, want := range cases {
		if got := reasonLine([]byte(in)); got != want {
			t.Errorf("reasonLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{limit: 4}
	_, _ = b.Write([]byte("ab"))
	_, _ = b.Write([]byte("cd"))
	if b.overflow || string(b.buf) != "abcd" {
		t.Fatalf("buf = %q overflow = %v", b.buf, b.overflow)
	}
	_, _ = b.Write([]byte("e"))
	if !b.overflow || string(b.buf) != "abcd" {
		t.Fatalf("buf = %q overflow = %v", b.buf, b.overflow)
	}
}

func TestValidateProvider(t *testing.T) {
	good := config.ImageCredentialProvider{
		Name: "ocm", Path: "/usr/local/bin/ocm-agent", APIVersion: OakestraAPIVersion,
		MatchImages: []string{"registry.example.com"},
	}
	if err := ValidateProvider(good); err != nil {
		t.Fatalf("ValidateProvider(good) = %v", err)
	}
	bad := map[string]func(*config.ImageCredentialProvider){
		"no name":       func(p *config.ImageCredentialProvider) { p.Name = "" },
		"relative path": func(p *config.ImageCredentialProvider) { p.Path = "ocm-agent" },
		"apiVersion":    func(p *config.ImageCredentialProvider) { p.APIVersion = "credentialprovider.kubelet.k8s.io/v1beta1" },
		"no patterns":   func(p *config.ImageCredentialProvider) { p.MatchImages = nil },
		"bad pattern":   func(p *config.ImageCredentialProvider) { p.MatchImages = []string{"a[.b"} },
	}
	for name, mutate := range bad {
		p := good
		mutate(&p)
		if err := ValidateProvider(p); err == nil {
			t.Errorf("%s: ValidateProvider() = nil, want an error", name)
		}
	}
}
