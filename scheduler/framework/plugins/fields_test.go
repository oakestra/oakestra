package plugins

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"reflect"
	"scheduler/framework"
	"slices"
	"strings"
	"testing"
)

// pluginsUnderTest has to contain every plugin of this package.
// TestPluginsUnderTest_Complete fails if one is missing.
var pluginsUnderTest = []framework.Plugin{
	VirtualizationMatch{},
	CPUMemFit{},
	CSIDriverFit{},
	GPUFit{},
	CPUMemSum{},
	CPUHeadroom{},
	FreeMemory{},
	Random{},
}

// TestFields_CoverEverythingRead blanks the candidate fields a plugin does not
// declare and checks that its answer stays the same. An undeclared field may
// not be sent by the Resource Abstractor, and the plugin would silently work
// with a zero value.
func TestFields_CoverEverythingRead(t *testing.T) {
	for _, p := range pluginsUnderTest {
		t.Run(p.Name(), func(t *testing.T) {
			if _, ok := p.(Random); ok {
				t.Skip("answers differ between calls by design")
			}
			rng := rand.New(rand.NewPCG(3, 4))
			answers := make(map[any]bool)
			for range 5000 {
				job, full := randomResources(rng), randomResources(rng)
				blanked := full
				keepFields(reflect.ValueOf(&blanked).Elem(), append(p.Fields(), "_id"))

				want, got := answer(t, p, job, full), answer(t, p, job, blanked)
				if got != want {
					t.Fatalf("answer changes from %v to %v without undeclared fields, Fields() = %v\njob %+v\ncandidate %+v",
						want, got, p.Fields(), job, full)
				}
				answers[want] = true
			}
			if len(answers) < 2 {
				t.Errorf("plugin gave the same answer every time, the generator does not exercise it")
			}
		})
	}
}

// answer runs p and reduces the result to a comparable value. Rejection
// messages are left out because they may quote fields only for the logs.
func answer(t *testing.T, p framework.Plugin, job, c framework.Resources) any {
	t.Helper()
	switch p := p.(type) {
	case framework.FilterPlugin:
		if st := p.Filter(context.Background(), framework.NewCycleState(), &job, &c); st != nil {
			return st.Reason
		}
		return "passes"
	case framework.ScorePlugin:
		s, err := p.Score(context.Background(), framework.NewCycleState(), &job, &c)
		if err != nil {
			t.Fatalf("Score: %v", err)
		}
		return s
	default:
		t.Fatalf("no candidate-facing extension point on %T", p)
		return nil
	}
}

// keepFields zeroes every field of v whose JSON name is not in keep.
func keepFields(v reflect.Value, keep []string) {
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if f.Anonymous && f.Tag.Get("json") == "" {
			keepFields(v.Field(i), keep)
		} else if !slices.Contains(keep, jsonName(f)) {
			v.Field(i).SetZero()
		}
	}
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

// TestFields_Exist catches misspelled names, which the Resource Abstractor
// would ignore without an error.
func TestFields_Exist(t *testing.T) {
	var known []string
	for _, f := range reflect.VisibleFields(reflect.TypeFor[framework.Resources]()) {
		if name := jsonName(f); name != "" {
			known = append(known, name)
		}
	}
	for _, p := range pluginsUnderTest {
		for _, name := range p.Fields() {
			if !slices.Contains(known, name) {
				t.Errorf("%s declares %q, which framework.Resources does not have", p.Name(), name)
			}
		}
	}
}

// TestPluginsUnderTest_Complete looks for types with a Fields method in the
// package source, so that a new plugin cannot skip the checks above.
func TestPluginsUnderTest_Complete(t *testing.T) {
	var tested []string
	for _, p := range pluginsUnderTest {
		typ := reflect.TypeOf(p)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		tested = append(tested, typ.Name())
	}

	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for name, file := range pkgs["plugins"].Files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Fields" {
				continue
			}
			recv := fn.Recv.List[0].Type
			if star, ok := recv.(*ast.StarExpr); ok {
				recv = star.X
			}
			found++
			if id, ok := recv.(*ast.Ident); ok && !slices.Contains(tested, id.Name) {
				t.Errorf("%s is missing from pluginsUnderTest", id.Name)
			}
		}
	}
	if found == 0 {
		t.Error("found no plugins in the package source")
	}
}
