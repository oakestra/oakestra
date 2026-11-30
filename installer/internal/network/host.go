package network

import (
	"errors"
	"regexp"
)

var dnsHost = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*\.?$`)

func ValidateHost(value string) error {
	if len(value) > 253 || !dnsHost.MatchString(value) {
		return errors.New("enter an IPv4 address or DNS hostname without a URL scheme or port")
	}
	return nil
}
