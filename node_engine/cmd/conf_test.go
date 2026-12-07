package cmd

import (
	"go_node_engine/credentialprovider"
	"reflect"
	"testing"
)

func parseAddCredentialProvider(t *testing.T, args ...string) ([]string, error) {
	t.Helper()
	providerMatchImages = nil
	providerAPIVersion = credentialprovider.OakestraAPIVersion
	flags := addCredentialProviderCmd.Flags()
	t.Cleanup(func() {
		providerMatchImages = nil
		_ = flags.Set("api-version", credentialprovider.OakestraAPIVersion)
	})
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	return flags.Args(), nil
}

func TestAddCredentialProviderArgsAfterDashDash(t *testing.T) {
	args, err := parseAddCredentialProvider(t,
		"ocm", "/usr/local/bin/ocm-agent",
		"--match-image", "registry.example.com", "-m", "*.example.com:5000",
		"--", "image-credential", "--state-dir", "/etc/oakestra/credentials-manager", "-m", "x")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{"ocm", "/usr/local/bin/ocm-agent", "image-credential", "--state-dir", "/etc/oakestra/credentials-manager", "-m", "x"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
	if want := []string{"registry.example.com", "*.example.com:5000"}; !reflect.DeepEqual(providerMatchImages, want) {
		t.Fatalf("match images = %q, want %q", providerMatchImages, want)
	}
	if providerAPIVersion != credentialprovider.OakestraAPIVersion {
		t.Fatalf("apiVersion = %q, want the Oakestra one by default", providerAPIVersion)
	}
}

func TestAddCredentialProviderUnknownFlagWithoutDashDash(t *testing.T) {
	// A provider flag before "--" is refused instead of silently changing
	// what is stored.
	if _, err := parseAddCredentialProvider(t, "ocm", "/usr/local/bin/ocm-agent", "-m", "r.example.com", "image-credential", "--state-dir", "/x"); err == nil {
		t.Fatal("parse succeeded, want an unknown flag error")
	}
}

func TestAddCredentialProviderAPIVersionFlag(t *testing.T) {
	if _, err := parseAddCredentialProvider(t, "ecr", "/usr/local/bin/ecr-credential-provider",
		"--api-version", credentialprovider.KubeletAPIVersion, "-m", "*.dkr.ecr.*.amazonaws.com"); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if providerAPIVersion != credentialprovider.KubeletAPIVersion {
		t.Fatalf("apiVersion = %q", providerAPIVersion)
	}
}
