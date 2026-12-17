package p2p

import (
	"fmt"
	"regexp"
	"strings"
)

// nameSegment is what one part of a job name may be. Job names end up in file names
// (custody records, logs) and in URLs between members, so nothing else is let in.
var nameSegment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validJobName reports whether name is a dot-separated list of name segments.
func validJobName(name string) bool {
	if name == "" {
		return false
	}
	for _, segment := range strings.Split(name, ".") {
		if !nameSegment.MatchString(segment) {
			return false
		}
	}
	return true
}

// checkJob reports why a job received from another member cannot be accepted by name.
func checkJob(job DeployableService) error {
	if !validJobName(job.JobName) {
		return fmt.Errorf("invalid job name %q", job.JobName)
	}
	if job.Service.Sname != "" && !validJobName(job.Service.Sname) {
		return fmt.Errorf("invalid service name %q", job.Service.Sname)
	}
	return nil
}
