package hooks

import "testing"

var testOnly = func() {}

func init() {
	registry["fake"] = func() {}
	overwritten["one"] = func() {}
	twice["one"] = func() {}
	replace = func() { fromClosure["one"] = nil }
	registry["last"] = func() {}
}

var replace func()

func TestMain(m *testing.M) {
	inTestMain = 2
	m.Run()
}

func TestWrites(t *testing.T) {
	enabled = false
	left, right = 3, 4
	field.enabled = true
	element.limits[1] = 5
	(*pointer).enabled = true
	*(&address) = 6
	stored.Store(true)
	counted++
	for ranged = range 3 {
	}
	handlers["fake"] = func() {}
	delete(emptied, "a")
	copy(sliced[1:], sliced)
	replacedMap = nil
	testOnly = nil
	_, _ = errFixed, table["none"]
	_, _ = OnlyRead, pattern.MatchString("a")
}
