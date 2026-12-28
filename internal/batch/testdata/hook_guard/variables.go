package hooks

import (
	"errors"
	"regexp"
	"sync/atomic"
	"time"
)

type clock func() time.Time

type settings struct {
	enabled bool
	limits  [2]int
	Flags   [2]atomic.Bool
}

var neverReplaced = func() error { return nil } // hook

var namedType clock = time.Now // hook

var (
	declaredOnly func(string) string         // hook
	first, both  = time.Now, errors.New("x") // hook
)

var (
	enabled     = true                             // hook
	left, right = 1, 2                             // hook // hook
	field       = settings{}                       // hook
	element     = settings{}                       // hook
	pointer     = &settings{}                      // hook
	address     = 1                                // hook
	stored      atomic.Bool                        // hook
	counted     = 1                                // hook
	ranged      = 1                                // hook
	inTestMain  = 1                                // hook
	handlers    = map[string]func(){}              // hook
	emptied     = map[string]int{"a": 1}           // hook
	sliced      = []int{1, 2}                      // hook
	replacedMap = map[string]int{}                 // hook
	overwritten = map[string]func(){"one": nil}    // hook
	twice       = map[string]func(){}              // hook
	fromClosure = map[string]func(){}              // hook
	byPackage   = "written by the package itself"  // hook
	Exported    = "written by another package"     // hook
	Shared      = settings{}                       // hook
	Taken       = "its address leaves the package" // hook
	Stored      atomic.Bool                        // hook
	Flagged     settings                           // hook
)

var (
	errFixed   = errors.New("never written")
	table      = map[string]func(){"none": func() {}}
	registry   = map[string]func(){}
	shadowed   = 1
	hidden     = 1
	locked     atomic.Bool
	pattern    = regexp.MustCompile("a")
	OnlyRead   = "read by another package"
	Loaded     = reading{}
	Pattern    = regexp.MustCompile("b")
	OtherOwner = "another package writes its own variable of this name"
)

func init() {
	registry["builtin"] = func() {}
	twice["one"] = func() {}
}

func use() {
	byPackage = "changed"
	shadowed := 2
	shadowed++
	locked.Store(true)
	_, _ = shadowed, registry["builtin"]
	registry["builtin"]()
}

func parameter(hidden int) { hidden = 3; _ = hidden }

type reading struct{}

func (reading) String() string { return "read" }
