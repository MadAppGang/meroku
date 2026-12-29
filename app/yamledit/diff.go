package yamledit

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// Diff returns the edits that turn the data in src into want. List entries with
// an identity are matched by it, others by their value. An entry that only
// changed its place is moved.
func Diff(src []byte, want map[string]interface{}, ids Identity) (edits []Edit, err error) {
	d, err := load(src)
	if err != nil {
		return nil, err
	}
	wanted, err := normalizeMap(want)
	if err != nil {
		return nil, err
	}
	defer recoverError(&err)
	f := &differ{document: d, ids: ids}
	f.maps(nil, d.data, wanted)
	return f.edits, nil
}

type differ struct {
	*document
	ids   Identity
	edits []Edit
}

func (f *differ) add(op Op, p Path, v interface{}) {
	f.edits = append(f.edits, Edit{Path: p, Op: op, Value: v})
}

func (f *differ) values(at Path, was, now interface{}) {
	if equalData(was, now) {
		return
	}
	if a, ok := was.(anyMap); ok {
		if b, ok := now.(anyMap); ok && f.canStep(a, b) {
			f.maps(at, a, b)
			return
		}
	}
	if a, ok := was.([]interface{}); ok && len(a) > 0 {
		if b, ok := now.([]interface{}); ok && len(b) > 0 {
			f.lists(at, a, b)
			return
		}
	}
	f.add(Set, at, now)
}

// canStep reports whether steps can name every key that differs. A new key that
// is not a string cannot be named, nor can one of two keys with one text.
func (f *differ) canStep(was, now anyMap) bool {
	for key := range was {
		if found, ok := findKey(was, keyText(key)); !ok || found != key {
			return false
		}
	}
	for key := range now {
		if _, isString := key.(string); !isString {
			if _, exists := was[key]; !exists {
				return false
			}
		} else if found, _ := findKey(was, key.(string)); found != key {
			return false
		}
	}
	return true
}

func (f *differ) maps(at Path, was, now anyMap) {
	for _, key := range sortedKeys(was) {
		if _, stays := now[key]; !stays {
			f.add(Remove, at.Append(Key(keyText(key))), nil)
		}
	}
	for _, key := range sortedKeys(now) {
		next := at.Append(Key(keyText(key)))
		if old, exists := was[key]; exists {
			f.values(next, old, now[key])
		} else {
			f.add(Set, next, now[key])
		}
	}
}

// matchKey is what an entry is matched by.
type matchKey struct {
	text  string
	named bool // text is the identity, not the value
}

func (f *differ) keysOf(at Path, list []interface{}) []matchKey {
	keys := make([]matchKey, len(list))
	seen := map[matchKey]int{}
	for i, item := range list {
		keys[i] = matchKey{text: canon(item)}
		m, isMap := item.(anyMap)
		if !isMap || f.ids == nil {
			continue
		}
		if id, ok := f.ids(at, stringKeyed(m)); ok {
			keys[i] = matchKey{text: id, named: true}
			seen[keys[i]]++
		}
	}
	for i, k := range keys {
		if seen[k] > 1 {
			keys[i] = matchKey{text: canon(list[i])}
		}
	}
	return keys
}

// stringKeyed gives an entry the form callers know from decoded YAML.
func stringKeyed(m anyMap) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if name, ok := k.(string); ok {
			out[name] = v
		}
	}
	return out
}

func (f *differ) lists(at Path, was, now []interface{}) {
	oldKeys, newKeys := f.keysOf(at, was), f.keysOf(at, now)
	pairs := commonOrder(oldKeys, newKeys)

	newByKey, oldByKey := map[matchKey]int{}, map[matchKey]int{}
	matchedOld, matchedNew := map[int]bool{}, map[int]bool{}
	for _, pair := range pairs {
		matchedOld[pair[0]], matchedNew[pair[1]] = true, true
	}
	for i, k := range oldKeys {
		if !matchedOld[i] {
			oldByKey[k] = i
		}
	}
	for j, k := range newKeys {
		if !matchedNew[j] {
			newByKey[k] = j
		}
	}
	isBlock := false
	if parent, i, ok := f.find(at); ok {
		isBlock = !isFlow(f.entries[parent][i].value)
	}

	changed := map[int]int{} // new position to the old one of an entry changed in place
	moves := map[int]int{}   // new position to the old one of an entry that moves
	gone := map[int]bool{}
	i, j := 0, 0
	for _, pair := range append(pairs, [2]int{len(was), len(now)}) {
		// Between two matches, entries without an identity are changed in place
		// when as many go as come and none of them has another place. The new
		// form may have an identity: the entry got one.
		inPlace := pair[0]-i == pair[1]-j
		for k := i; k < pair[0]; k++ {
			_, elsewhere := newByKey[oldKeys[k]]
			inPlace = inPlace && !oldKeys[k].named && !elsewhere
		}
		for k := j; k < pair[1]; k++ {
			_, elsewhere := oldByKey[newKeys[k]]
			inPlace = inPlace && !elsewhere
		}
		for k := i; k < pair[0]; k++ {
			target, stays := newByKey[oldKeys[k]]
			_, taken := moves[target]
			switch {
			case inPlace:
				changed[j+k-i] = k
			case stays && !taken && isBlock && equalData(was[k], now[target]):
				moves[target] = k
			default:
				gone[k] = true
			}
		}
		i, j = pair[0]+1, pair[1]+1
	}

	for _, pair := range pairs {
		changed[pair[1]] = pair[0]
	}
	position := 0
	for j := range now {
		if old, ok := changed[j]; ok {
			if !equalData(was[old], now[j]) {
				f.refuseTwins(at, old, was)
			}
			f.values(at.Append(Index(old)), was[old], now[j])
			position = old + 1
		} else if old, ok := moves[j]; ok {
			f.edits = append(f.edits, Edit{Op: Move, From: at.Append(Index(old)), Path: at.Append(Index(position))})
		} else {
			f.add(Insert, at.Append(Index(position)), now[j])
		}
	}
	for i := range was {
		if gone[i] {
			f.refuseTwins(at, i, was)
			f.add(Remove, at.Append(Index(i)), nil)
		}
	}
}

// refuseTwins stops a change of an entry whose identity another one shares.
func (f *differ) refuseTwins(at Path, i int, was []interface{}) {
	m, ok := was[i].(anyMap)
	if !ok || f.ids == nil {
		return
	}
	id, ok := f.ids(at, stringKeyed(m))
	if !ok {
		return
	}
	for j, other := range was {
		o, isMap := other.(anyMap)
		if j == i || !isMap {
			continue
		}
		if twin, ok := f.ids(at, stringKeyed(o)); ok && twin == id {
			line := 0
			if parent, k, ok := f.find(at.Append(Index(max(i, j)))); ok {
				line = f.lineOf(f.entries[parent][k].start) + 1
			}
			fail(&AmbiguousError{Reason: fmt.Sprintf("%s has two entries named %q", at, id), Line: line})
		}
	}
}

// commonOrder returns the longest run of equal keys that both lists have in the
// same order, as pairs of positions.
func commonOrder(a, b []matchKey) [][2]int {
	length := make([][]int, len(a)+1)
	for i := range length {
		length[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				length[i][j] = length[i+1][j+1] + 1
			} else {
				length[i][j] = max(length[i+1][j], length[i][j+1])
			}
		}
	}
	var pairs [][2]int
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] == b[j]:
			pairs = append(pairs, [2]int{i, j})
			i, j = i+1, j+1
		case length[i+1][j] >= length[i][j+1]:
			i++
		default:
			j++
		}
	}
	return pairs
}

// removals returns the entries the edits remove, with their collections.
func (d *document) removals(edits []Edit, visit func(e Edit, parent *yaml.Node, i int)) {
	for _, e := range edits {
		if e.Op != Remove {
			continue
		}
		parent, i, ok := d.find(e.Path)
		if !ok {
			fail(&PathError{Path: e.Path, Reason: "does not exist"})
		}
		visit(e, parent, i)
	}
}
