package main

import "testing"

func TestResolveSource(t *testing.T) {
	const base = "/mnt/oakestra/hostpath"
	for _, c := range []struct{ name, source, base, want string }{
		{"no base leaves the source alone", "/srv/data", "", "/srv/data"},
		{"a source outside the subtree is placed inside it", "/srv/data", base, base + "/srv/data"},
		{"a relative source is placed inside it", "data", base, base + "/data"},
		{"a source already inside it is left alone", base + "/addons/openaiapi/ooa_data", base,
			base + "/addons/openaiapi/ooa_data"},
		{"the subtree itself is left alone", base, base, base},
		{"a trailing slash on the base is ignored", base + "/addons/x", base + "/", base + "/addons/x"},
		{"a name that only starts like the subtree is placed inside it", base + "x/data", base,
			base + "/mnt/oakestra/hostpathx/data"},
		{"a relative source cannot climb out", "../../etc/passwd", base, base + "/etc/passwd"},
		// A source that only looks as if it were inside the subtree: the
		// prefix is there, the path it names is not.
		{"climbing out of the subtree lands back in it", base + "/../../etc", base, base + "/mnt/etc"},
		{"climbing past the root lands back in it", base + "/../../../../etc/shadow", base,
			base + "/etc/shadow"},
		{"a source inside the subtree is cleaned", base + "/addons/./x/../x", base, base + "/addons/x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveSource(c.source, c.base); got != c.want {
				t.Errorf("resolveSource(%q, %q) = %q, want %q", c.source, c.base, got, c.want)
			}
		})
	}
}
