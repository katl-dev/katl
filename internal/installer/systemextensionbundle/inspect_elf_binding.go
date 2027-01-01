package systemextensionbundle

import (
	"maps"
	"slices"
)

// symbolBinder indexes what symbol binding reads of a bundle, so that binding
// one reference does not search the bundle again.
//
// Objects and the baseline libraries they need are numbered, and a set of them
// is a bit set. A bundle holds at most two images and an image a bounded number
// of inodes, so a set has a bounded number of words, and reading one costs a
// bounded time however large the bundle is.
type symbolBinder struct {
	*inspector
	// definers lists the shared objects that define each symbol, which are all
	// that can resolve an unversioned reference. executables is the same for
	// the other objects, and is built when a refusal first needs it.
	definers, executables map[string][]*elfObject
	// definerSets holds, as a set, the definers of a symbol that has more of
	// them than a set has words.
	definerSets map[string]objectSet

	// names lists the objects and needed the baseline sonames, both in the
	// order of their numbers. The sonames are numbered after the objects.
	names, needed []string
	words         int

	// stack holds the objects whose strongly connected component is open.
	stack   []*elfObject
	visited int
}

// elfReach is what the DT_NEEDED closure of an object provides. The objects of
// one dependency cycle share it.
type elfReach struct {
	// members holds the object, the libraries it needs transitively and the
	// baseline libraries that it or any of those needs.
	members objectSet
	// baseline lists, sorted, the baseline libraries in members.
	baseline []string
	err      error
}

type objectSet []uint64

func (s objectSet) add(n int)      { s[n/64] |= 1 << (n % 64) }
func (s objectSet) has(n int) bool { return s[n/64]&(1<<(n%64)) != 0 }

func (i *inspector) newSymbolBinder() *symbolBinder {
	b := &symbolBinder{inspector: i, names: slices.Sorted(maps.Keys(i.objects)), definerSets: make(map[string]objectSet)}
	needed := make(map[string]struct{})
	for n, name := range b.names {
		object := i.objects[name]
		object.index = n
		// closure reports the error of an object's links.
		links, _ := i.links(object)
		for _, soname := range links.baseline {
			needed[soname] = struct{}{}
		}
	}
	b.needed = slices.Sorted(maps.Keys(needed))
	b.words = (len(b.names) + len(b.needed) + 63) / 64
	b.definers = b.definersOf(true)
	return b
}

// definersOf lists, in path order, the shared or the other objects that define
// each symbol. The index is charged to the inspection budget.
func (b *symbolBinder) definersOf(shared bool) map[string][]*elfObject {
	definers := make(map[string][]*elfObject)
	for _, name := range b.names {
		object := b.objects[name]
		if object.shared != shared {
			continue
		}
		for symbol := range object.defined {
			if err := b.spendELF(len(symbol) + linkOverhead); err != nil {
				b.reject("ELF symbols", name, "%v. Reduce the bundle's symbols", err)
				return definers
			}
			definers[symbol] = append(definers[symbol], object)
		}
	}
	return definers
}

// reach returns what an object's closure provides.
func (b *symbolBinder) reach(object *elfObject) *elfReach {
	if object.reach == nil {
		b.visit(object)
	}
	return object.reach
}

// visit finds the strongly connected components that an object leads to
// (Tarjan). It completes each component after those it needs, so each DT_NEEDED
// edge is followed a constant number of times for the whole bundle.
func (b *symbolBinder) visit(object *elfObject) {
	b.visited++
	object.order, object.low = b.visited, b.visited
	open := len(b.stack)
	b.stack = append(b.stack, object)
	links, _ := b.links(object)
	for _, library := range links.bundled {
		switch {
		case library.order == 0:
			b.visit(library)
			object.low = min(object.low, library.low)
		case library.reach == nil:
			object.low = min(object.low, library.order)
		}
	}
	if object.low != object.order {
		return
	}

	component := b.stack[open:]
	b.stack = b.stack[:open]
	reach := &elfReach{members: make(objectSet, b.words)}
	for _, member := range component {
		reach.members.add(member.index)
		links, err := b.links(member)
		if err != nil {
			reach.err = err
		}
		for _, soname := range links.baseline {
			n, _ := slices.BinarySearch(b.needed, soname)
			reach.members.add(len(b.names) + n)
		}
		for _, library := range links.bundled {
			// A library without a reach is in this component.
			if library.reach == nil {
				continue
			}
			for word, bits := range library.reach.members {
				b.bindingSteps++
				reach.members[word] |= bits
			}
			if library.reach.err != nil {
				reach.err = library.reach.err
			}
		}
	}
	for n, soname := range b.needed {
		if reach.members.has(len(b.names) + n) {
			reach.baseline = append(reach.baseline, soname)
		}
	}
	for _, member := range component {
		member.reach = reach
	}
}

// bundledDefines reports whether a library in the object's closure, other than
// the object itself, defines a symbol. It reads the definers when they are
// fewer than the words of a set, and two sets otherwise.
func (b *symbolBinder) bundledDefines(object *elfObject, symbol string) bool {
	definers, members := b.definers[symbol], b.reach(object).members
	if len(definers) <= b.words {
		return slices.ContainsFunc(definers, func(definer *elfObject) bool {
			b.bindingSteps++
			return definer != object && members.has(definer.index)
		})
	}

	set := b.definerSets[symbol]
	if set == nil {
		set = make(objectSet, b.words)
		for _, definer := range definers {
			b.bindingSteps++
			set.add(definer.index)
		}
		b.definerSets[symbol] = set
	}
	for word, bits := range members {
		b.bindingSteps++
		common := bits & set[word]
		if word == object.index/64 {
			common &^= 1 << (object.index % 64)
		}
		if common != 0 {
			return true
		}
	}
	return false
}

// named returns the paths of the first definers of a symbol other than the
// object, as many as a refusal quotes, and how many others there are.
func (b *symbolBinder) named(definers []*elfObject, object *elfObject, symbol string) ([]string, int) {
	if len(definers) == 0 {
		return nil, 0
	}
	total := len(definers)
	// definers holds the object when it is of their kind and defines the symbol.
	if _, ok := object.defined[symbol]; ok && object.shared == definers[0].shared {
		total--
	}
	var paths []string
	for _, definer := range definers {
		if len(paths) == min(total, maxQuotedNames) {
			break
		}
		b.bindingSteps++
		if definer != object {
			paths = append(paths, definer.path)
		}
	}
	return paths, total
}
