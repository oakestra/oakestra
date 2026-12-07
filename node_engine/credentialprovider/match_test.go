package credentialprovider

import "testing"

func TestMatchImage(t *testing.T) {
	cases := []struct {
		pattern, image string
		want           bool
	}{
		// plain host
		{"registry.example.com", "registry.example.com/team/app:1.0", true},
		{"registry.example.com", "registry.example.com/app@sha256:abc", true},
		{"registry.example.com", "other.example.com/team/app:1.0", false},
		{"registry.example.com", "sub.registry.example.com/app", false},
		// globs per host part, same number of parts
		{"*.example.com", "registry.example.com/app", true},
		{"*.example.com", "a.b.example.com/app", false},
		{"*.example.com", "example.com/app", false},
		{"*.dkr.ecr.*.amazonaws.com", "123456789012.dkr.ecr.eu-central-1.amazonaws.com/app:latest", true},
		{"*.dkr.ecr.*.amazonaws.com", "123456789012.dkr.ecr.eu-central-1.amazonaws.com.cn/app", false},
		// ports must be equal and are not globbed
		{"registry.example.com:5000", "registry.example.com:5000/app", true},
		{"registry.example.com:5000", "registry.example.com/app", false},
		{"registry.example.com", "registry.example.com:5000/app", false},
		{"localhost:5000", "localhost:5000/demo/api:1.0", true},
		{"fakeoak:5000", "fakeoak:5000/demo/api:1.0", true},
		// path prefix
		{"registry.example.com/team", "registry.example.com/team/app:1.0", true},
		{"registry.example.com/team", "registry.example.com/other/app:1.0", false},
		{"registry.example.com/team/app", "registry.example.com/team/app:1.0", true},
		// a tag is not part of the path
		{"registry.example.com/team/app:1.0", "registry.example.com/team/app:1.0", false},
		// Docker Hub defaults
		{"docker.io", "nginx", true},
		{"docker.io", "nginx:1.27", true},
		{"docker.io/library", "nginx", true},
		{"docker.io/library/nginx", "docker.io/library/nginx:latest", true},
		{"docker.io/acme", "acme/app:1.0", true},
		{"docker.io/acme", "index.docker.io/acme/app", true},
		{"docker.io", "registry.example.com/nginx", false},
		{"*.io", "nginx", true},
	}
	for _, c := range cases {
		if got := MatchImage(c.pattern, c.image); got != c.want {
			t.Errorf("MatchImage(%q, %q) = %v, want %v", c.pattern, c.image, got, c.want)
		}
	}
}

func TestRegistryHost(t *testing.T) {
	cases := map[string]string{
		"nginx":                                 "docker.io",
		"nginx:1.27":                            "docker.io",
		"acme/app":                              "docker.io",
		"docker.io/acme/app":                    "docker.io",
		"index.docker.io/acme/app":              "docker.io",
		"localhost/app":                         "localhost",
		"localhost:5000/app":                    "localhost:5000",
		"fakeoak:5000/demo/api:1.0":             "fakeoak:5000",
		"ghcr.io/oakestra/app@sha256:deadbeef":  "ghcr.io",
		"registry.example.com/a/b/c:1@sha256:0": "registry.example.com",
	}
	for image, want := range cases {
		if got := RegistryHost(image); got != want {
			t.Errorf("RegistryHost(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestRequestHost(t *testing.T) {
	cases := map[string]string{
		"docker.io":            "registry-1.docker.io",
		"index.docker.io":      "registry-1.docker.io",
		"registry.example.com": "registry.example.com",
		"fakeoak:5000":         "fakeoak:5000",
	}
	for host, want := range cases {
		if got := RequestHost(host); got != want {
			t.Errorf("RequestHost(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestValidatePattern(t *testing.T) {
	for _, ok := range []string{"registry.example.com", "*.example.com:5000/team", "docker.io"} {
		if err := ValidatePattern(ok); err != nil {
			t.Errorf("ValidatePattern(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "  ", "registry[.example.com", "registry.example.com:port"} {
		if err := ValidatePattern(bad); err == nil {
			t.Errorf("ValidatePattern(%q) = nil, want an error", bad)
		}
	}
}
