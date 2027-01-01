package systemextensionbundle

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/glibcabi"
)

const bindingLibraryDir = "/opt/katl/demo/lib"

// bindingInspector holds objects as the image readers would leave them, so that
// closure checks run on graphs that are impractical to link.
func bindingInspector(t *testing.T, objects ...*elfObject) *inspector {
	t.Helper()
	baseline, err := glibcabi.Baseline()
	if err != nil {
		t.Fatal(err)
	}
	check := &inspector{libraryDir: bindingLibraryDir, baseline: baseline, elfBudget: 1 << 30, objects: make(map[string]*elfObject), sysext: map[string]extensionimage.Entry{bindingLibraryDir: {Type: extensionimage.TypeDirectory}}}
	for _, object := range objects {
		check.objects[object.path] = object
		check.sysext[object.path] = extensionimage.Entry{Type: extensionimage.TypeRegular}
	}
	return check
}

func bindingLibrary(n int) *elfObject {
	return &elfObject{path: fmt.Sprintf("%s/l%04d.so", bindingLibraryDir, n), shared: true, defined: make(map[string]struct{})}
}

func (o *elfObject) soname() string { return strings.TrimPrefix(o.path, bindingLibraryDir+"/") }

// ADR-020, Library closure: the verdict on every reference of random dependency
// graphs, with cycles and symbols that few or many libraries define, matches a
// search of each object's closure.
func TestBindSymbolsMatchesClosureSearch(t *testing.T) {
	const libraries, programs = 150, 20
	baselineLibraries := []string{"libc.so.6", "libm.so.6"}
	for seed := range uint64(20) {
		random := rand.New(rand.NewPCG(seed, 0))
		symbols := []string{"memcpy", "cos", "s0", "s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9"}
		var objects []*elfObject
		for n := range libraries + programs {
			object := bindingLibrary(n)
			if n >= libraries {
				object.path, object.shared = fmt.Sprintf("/opt/katl/demo/bin/p%02d", n), false
			}
			objects = append(objects, object)
		}
		byName := make(map[string]*elfObject)
		for _, object := range objects[:libraries] {
			byName[object.soname()] = object
		}
		// Low symbols are rare and high symbols have more definers than a set
		// of these objects has words.
		for n, symbol := range symbols[2:] {
			for range 1 + n*n/2 {
				objects[random.IntN(len(objects))].defined[symbol] = struct{}{}
			}
		}
		for _, object := range objects {
			for range random.IntN(3) {
				object.needed = append(object.needed, objects[random.IntN(libraries)].soname())
			}
			if random.IntN(20) == 0 {
				object.needed = append(object.needed, baselineLibraries[random.IntN(len(baselineLibraries))])
			}
			for _, n := range random.Perm(len(symbols))[:random.IntN(6)] {
				object.unbound = append(object.unbound, symbols[n])
			}
		}
		check := bindingInspector(t, objects...)

		check.closure(nil)

		refusals := errors.Join(check.failures...)
		got := make(map[string]string)
		for _, failure := range check.failures {
			at, message, _ := strings.Cut(failure.Error(), ": ")
			symbol, _, _ := strings.Cut(message, " ")
			got[at+" "+symbol] = message
		}
		want := 0
		for _, object := range objects {
			closure := map[*elfObject]bool{object: true}
			baseline := make(map[string]bool)
			for queue := []*elfObject{object}; len(queue) > 0; queue = queue[1:] {
				for _, soname := range queue[0].needed {
					if library := byName[soname]; library == nil {
						baseline[soname] = true
					} else if !closure[library] {
						closure[library] = true
						queue = append(queue, library)
					}
				}
			}
			for _, symbol := range object.unbound {
				bound, others := false, 0
				for _, definer := range objects[:libraries] {
					if _, defines := definer.defined[symbol]; defines && definer != object {
						others++
						bound = bound || closure[definer]
					}
				}
				for soname := range baseline {
					bound = bound || check.baseline.HasExport(soname, symbol)
				}
				key := fmt.Sprintf("ELF symbols at %q %s", object.path, symbol)
				message, refused := got[key]
				if refused == bound {
					t.Fatalf("seed %d: %s refused = %v, want %v\n%v", seed, key, refused, !bound, refusals)
				}
				if bound {
					continue
				}
				want++
				if others > 3 {
					if more := fmt.Sprintf(" and %d more, each of which defines it", others-3); !strings.Contains(message, more) {
						t.Fatalf("seed %d: %s = %q, want it to say %q", seed, key, message, more)
					}
				}
			}
		}
		if len(check.failures) != want {
			t.Fatalf("seed %d: %d failures, want %d\n%v", seed, len(check.failures), want, refusals)
		}
	}
}

// The work of binding grows with the size of the bundle, not with the number of
// referring objects times the number of definers or of libraries.
func TestBindSymbolsWorkIsBounded(t *testing.T) {
	// A search of each referrer's definers costs the three counts multiplied.
	t.Run("many definers of the symbols that many objects use", func(t *testing.T) {
		const definers, referrers, symbols = 200, 200, 100
		var names []string
		for n := range symbols {
			names = append(names, fmt.Sprintf("helper%03d", n))
		}
		var objects []*elfObject
		for n := range definers {
			object := bindingLibrary(n)
			for _, name := range names {
				object.defined[name] = struct{}{}
			}
			objects = append(objects, object)
		}
		for n := range referrers {
			object := bindingLibrary(definers + n)
			object.needed, object.unbound = []string{objects[definers-1].soname()}, names
			objects = append(objects, object)
		}
		check := bindingInspector(t, objects...)

		check.closure(nil)

		if err := errors.Join(check.failures...); err != nil {
			t.Fatal(err)
		}
		bound := 10 * (definers + referrers) * symbols
		if check.bindingSteps > bound {
			t.Errorf("binding took %d steps, want at most %d", check.bindingSteps, bound)
		}
	})

	// A search of the closure from every object visits the chain once for each
	// of its libraries.
	t.Run("long dependency chain", func(t *testing.T) {
		const length = 4000
		var objects []*elfObject
		for n := range length {
			object := bindingLibrary(n)
			object.unbound = []string{"helper"}
			if n+1 < length {
				object.needed = []string{bindingLibrary(n + 1).soname()}
			} else {
				object.unbound = nil
				object.defined["helper"] = struct{}{}
			}
			objects = append(objects, object)
		}
		check := bindingInspector(t, objects...)

		allocated := totalAlloc(func() { check.closure(nil) })

		if err := errors.Join(check.failures...); err != nil {
			t.Fatal(err)
		}
		t.Logf("%d steps, %d bytes allocated", check.bindingSteps, allocated)
		// A set of these objects has 63 words.
		if bound := 100 * length; check.bindingSteps > bound {
			t.Errorf("binding took %d steps, want at most %d", check.bindingSteps, bound)
		}
		if bound := uint64(16 << 20); allocated > bound {
			t.Errorf("allocated %d bytes, want at most %d", allocated, bound)
		}
	})

	t.Run("refusals that many libraries define", func(t *testing.T) {
		const count, symbols = 500, 16
		var names []string
		for n := range symbols {
			names = append(names, fmt.Sprintf("helper%02d", n))
		}
		var objects []*elfObject
		for n := range count {
			object := bindingLibrary(n)
			for _, name := range names {
				object.defined[name] = struct{}{}
			}
			object.unbound = names
			objects = append(objects, object)
		}
		check := bindingInspector(t, objects...)

		check.closure(nil)

		expectInspection(t, errors.Join(check.failures...), "one of "+bindingLibraryDir+"/l0001.so, "+bindingLibraryDir+"/l0002.so, "+bindingLibraryDir+"/l0003.so and 496 more")
		if bound := 20 * count * symbols; check.bindingSteps > bound {
			t.Errorf("binding took %d steps, want at most %d", check.bindingSteps, bound)
		}
	})

	t.Run("refusals that many executables define", func(t *testing.T) {
		const count = 2000
		var objects []*elfObject
		for n := range count {
			library := bindingLibrary(n)
			library.unbound = []string{"helper"}
			program := &elfObject{path: fmt.Sprintf("/opt/katl/demo/bin/p%04d", n), defined: map[string]struct{}{"helper": {}}}
			objects = append(objects, library, program)
		}
		check := bindingInspector(t, objects...)

		allocated := totalAlloc(func() { check.closure(nil) })

		expectInspection(t, errors.Join(check.failures...), "the executables /opt/katl/demo/bin/p0000, /opt/katl/demo/bin/p0001, /opt/katl/demo/bin/p0002 and 1997 more")
		t.Logf("%d steps, %d bytes allocated", check.bindingSteps, allocated)
		// Collecting the executables for each refusal allocates about 200 MiB.
		if bound := uint64(24 << 20); allocated > bound {
			t.Errorf("allocated %d bytes, want at most %d", allocated, bound)
		}
	})
}
