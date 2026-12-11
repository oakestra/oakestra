package scope

import "testing"

func id(app, appns, svcns string) Identity {
	return Identity{AppName: app, AppNamespace: appns, ServiceNamespace: svcns}
}

func shared(apps ...string) Rule { return Rule{Level: Shared, Apps: apps} }

// app1.test.s1.test, app1.test.s1.develop and app2.test.s1.test, scoped as
// inbound/outbound service/shared[app2], app/service and shared[app1]/app.
func TestAllowedNeedsBothEnds(t *testing.T) {
	s1, v1 := id("app1", "test", "test"), Visibility{Inbound: Rule{Level: Service}, Outbound: shared("app2.test")}
	s2, v2 := id("app1", "test", "develop"), Visibility{Inbound: Rule{Level: App}, Outbound: Rule{Level: Service}}
	s3, v3 := id("app2", "test", "test"), Visibility{Inbound: shared("app1.test"), Outbound: Rule{Level: App}}

	for _, tc := range []struct {
		name string
		got  bool
		want bool
	}{
		{"s1 -> s2: shared outbound includes the own app", Allowed(s1, v1, s2, v2), true},
		{"s1 -> s3: both ends list the other app", Allowed(s1, v1, s3, v3), true},
		{"s2 -> s1: outbound stops at the service namespace", Allowed(s2, v2, s1, v1), false},
		{"s3 -> s1: outbound stops at the app", Allowed(s3, v3, s1, v1), false},
		{"s3 -> s2: outbound stops at the app", Allowed(s3, v3, s2, v2), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestDefaultIsApp(t *testing.T) {
	var def Visibility
	if !Allowed(id("a", "ns", "x"), def, id("a", "ns", "y"), def) {
		t.Error("services of one app must reach each other by default")
	}
	if Allowed(id("a", "ns", "x"), def, id("b", "ns", "x"), def) {
		t.Error("services of different apps must not reach each other by default")
	}
}

func TestServiceScopeIsTheServiceNamespace(t *testing.T) {
	svc := Visibility{Inbound: Rule{Level: Service}, Outbound: Rule{Level: Service}}
	if !Allowed(id("a", "ns", "develop"), svc, id("a", "ns", "develop"), svc) {
		t.Error("same app and service namespace must be allowed")
	}
	if Allowed(id("a", "ns", "develop"), svc, id("a", "ns", "test"), svc) {
		t.Error("another service namespace must be refused")
	}
	if Allowed(id("a", "ns", "develop"), svc, id("b", "ns", "develop"), svc) {
		t.Error("the same service namespace in another app must be refused")
	}
}

func TestPlatformIsReachableWithoutDeclaringIt(t *testing.T) {
	platform := Visibility{Inbound: Rule{Level: Platform}}
	var def Visibility
	if !Allowed(id("a", "ns", "x"), def, id("p", "ns", "x"), platform) {
		t.Error("a default caller must reach a platform service")
	}
	confined := Visibility{Outbound: Rule{Level: Service}}
	if Allowed(id("a", "ns", "x"), confined, id("p", "ns", "x"), platform) {
		t.Error("a caller confined to its service namespace must not reach a platform service")
	}
	if Allowed(id("p", "ns", "x"), platform, id("a", "ns", "x"), def) {
		t.Error("a platform service must not reach into other apps")
	}
}

func TestValidate(t *testing.T) {
	for name, v := range map[string]Visibility{
		"platform outbound":   {Outbound: Rule{Level: Platform}},
		"shared without apps": {Inbound: Rule{Level: Shared}},
		"app with a list":     {Inbound: Rule{Level: App, Apps: []string{"b.ns"}}},
		"unknown level":       {Outbound: Rule{Level: "cluster"}},
	} {
		if v.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := Visibility{Inbound: Rule{Level: Platform}, Outbound: shared("b.ns")}
	if err := ok.Validate(); err != nil {
		t.Errorf("valid visibility refused: %v", err)
	}
	if err := (Visibility{}).Validate(); err != nil {
		t.Errorf("default visibility refused: %v", err)
	}
}
