package credentialprovider

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
)

// dockerHubHost is the registry host Docker assumes for an image reference
// without one.
const dockerHubHost = "docker.io"

// RegistryHost returns the registry host of an image reference as it is
// written in image references, with Docker's defaults: docker.io when the
// reference names no host.
func RegistryHost(image string) string {
	host, _ := splitHost(stripDigest(image))
	return host
}

// RequestHost returns the host a registry client sends its requests to for
// a registry host as written in image references. Only Docker Hub differs.
func RequestHost(host string) string {
	if host == dockerHubHost || host == "index.docker.io" {
		return "registry-1.docker.io"
	}
	return host
}

// MatchImage reports whether pattern covers image, with the kubelet's
// matchImages rules: the pattern is a host, optionally with a port and a
// path. Each dot-separated part of the host may be a glob (filepath.Match),
// the number of parts must be equal, the port must be equal (no globs) and
// the pattern's path must be a prefix of the image's repository path.
// image is matched in the form the kubelet uses: with docker.io and
// library/ filled in and without tag or digest.
func MatchImage(pattern, image string) bool {
	ok, err := urlsMatch(pattern, normalizeImage(image))
	return err == nil && ok
}

// ValidatePattern checks that pattern is a usable matchImages entry.
func ValidatePattern(pattern string) error {
	if strings.TrimSpace(pattern) == "" {
		return errors.New("empty image pattern")
	}
	u, err := parseSchemelessURL(pattern)
	if err != nil {
		return fmt.Errorf("image pattern %q: %w", pattern, err)
	}
	host, _ := splitURL(u)
	for _, part := range host {
		if _, err := filepath.Match(part, ""); err != nil {
			return fmt.Errorf("image pattern %q: %w", pattern, err)
		}
	}
	return nil
}

// normalizeImage returns host/repository for image, the form the kubelet
// matches against (it calls this the repository to pull).
func normalizeImage(image string) string {
	host, rest := splitHost(stripDigest(image))
	// After the host only a tag can contain a colon.
	if i := strings.LastIndexByte(rest, ':'); i >= 0 {
		rest = rest[:i]
	}
	if host == dockerHubHost && !strings.Contains(rest, "/") {
		rest = "library/" + rest
	}
	return host + "/" + rest
}

func stripDigest(image string) string {
	if i := strings.IndexByte(image, '@'); i >= 0 {
		return image[:i]
	}
	return image
}

// splitHost applies Docker's rule: the first path component is a registry
// host if it contains a dot or a colon or is localhost.
func splitHost(name string) (host, rest string) {
	i := strings.IndexByte(name, '/')
	if i < 0 {
		return dockerHubHost, name
	}
	first := name[:i]
	if first == "localhost" || strings.ContainsAny(first, ".:") {
		if first == "index.docker.io" {
			first = dockerHubHost
		}
		return first, name[i+1:]
	}
	return dockerHubHost, name
}

// The functions below follow k8s.io/kubernetes/pkg/credentialprovider
// (ParseSchemelessURL, SplitURL, URLsMatch) so that a matchImages list
// written for the kubelet means the same here.

func parseSchemelessURL(s string) (*url.URL, error) {
	u, err := url.Parse("https://" + s)
	if err != nil {
		return nil, err
	}
	u.Scheme = ""
	return u, nil
}

func splitURL(u *url.URL) (parts []string, port string) {
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		host, port = u.Host, ""
	}
	return strings.Split(host, "."), port
}

func urlsMatch(glob, target string) (bool, error) {
	globURL, err := parseSchemelessURL(glob)
	if err != nil {
		return false, err
	}
	targetURL, err := parseSchemelessURL(target)
	if err != nil {
		return false, err
	}
	globParts, globPort := splitURL(globURL)
	targetParts, targetPort := splitURL(targetURL)
	if globPort != targetPort || len(globParts) != len(targetParts) {
		return false, nil
	}
	if !strings.HasPrefix(targetURL.Path, globURL.Path) {
		return false, nil
	}
	for i, globPart := range globParts {
		matched, err := filepath.Match(globPart, targetParts[i])
		if err != nil {
			return false, err
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}
