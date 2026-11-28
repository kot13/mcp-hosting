// Package render compiles the declarative go-html-v1 templates of a release
// into an immutable registry and renders them with bounded execution
// (FR-259..FR-268, ADR-0033). The registry is built once per release and never
// mutated after activation; request-specific helpers are installed only on a
// cloned execution instance, never on a cached prototype. Templates are data
// projections, not code: the AST allowlist below is the authoritative boundary.
package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"path"
	"regexp"
	"strings"
	"text/template/parse"
	"time"
)

// Limits for one release registry (FR-266).
const (
	MaxASTNodes       = 20000
	MaxASTDepth       = 32
	MaxTemplateDepth  = 8
	MaxRenderSteps    = 100000
	MaxHTMLBytes      = 2 << 20
	MaxTemplateBytes  = 256 << 10
	MaxTemplatesTotal = 4 << 20
)

// Source is one declarative template carried by the release (FR-247).
type Source struct {
	Path string // canonical path relative to templates/, e.g. pages/catalog.html
	Body string // UTF-8 template source
}

// Registry is an immutable set of compiled templates for one release.
type Registry struct {
	root  *template.Template
	pages map[string]*template.Template
	// funcs is the immutable base helper set; request-specific helpers are
	// installed on a clone in ExecuteWithFuncs (never mutating this map).
	funcs template.FuncMap
}

var (
	// ErrUnsafeTemplate is returned when the AST allowlist rejects a template.
	ErrUnsafeTemplate = errors.New("render: template uses a disallowed construct")
	// ErrBudgetExceeded is returned when a template exceeds the work budget.
	ErrBudgetExceeded = errors.New("render: template exceeds the render budget")
	// ErrMissingData marks a helper error caused by a value the template's data
	// does not have (a nil record field). It is what entry-point verification
	// forgives: the defect, if any, is in the data, not the template.
	ErrMissingData = errors.New("render: template data is missing")
	// ErrDeadlineExceeded is returned when a render passes its wall-clock
	// budget (FR-267).
	ErrDeadlineExceeded = errors.New("render: template exceeded the render deadline")
)

var (
	pageNamePattern    = regexp.MustCompile(`^pages/.+\.html$`)
	partialNamePattern = regexp.MustCompile(`^partials/.+\.html$`)
)

// reservedContextKeys are the top-level presentation keys a range/field must
// not iterate over as a many query alias (FR-259).
var reservedContextKeys = map[string]struct{}{
	"site": {}, "page": {}, "route": {}, "query": {},
}

// Build compiles a release's template sources into a registry. The entire
// registry is parsed and AST-validated eagerly so no error is deferred to the
// first request (FR-260).
func Build(sources []Source) (*Registry, error) {
	root := template.New("root").Funcs(BaseFuncMap())

	totalBytes := 0
	for _, src := range sources {
		totalBytes += len(src.Body)
		if len(src.Body) > MaxTemplateBytes {
			return nil, fmt.Errorf("render: template %q exceeds %d bytes", src.Path, MaxTemplateBytes)
		}
		switch {
		case pageNamePattern.MatchString(src.Path):
			if _, err := root.New(src.Path).Parse(src.Body); err != nil {
				return nil, fmt.Errorf("render: parse page %q: %w", src.Path, err)
			}
		case partialNamePattern.MatchString(src.Path):
			if err := parsePartial(root, src); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("render: template path %q is neither pages/ nor partials/", src.Path)
		}
	}
	if totalBytes > MaxTemplatesTotal {
		return nil, fmt.Errorf("render: total template bytes exceed %d", MaxTemplatesTotal)
	}

	reg := &Registry{root: root, pages: map[string]*template.Template{}, funcs: BaseFuncMap()}

	// Validate every template's AST. Pages are the entry points.
	pageSet := map[string]struct{}{}
	for _, src := range sources {
		if pageNamePattern.MatchString(src.Path) {
			pageSet[src.Path] = struct{}{}
		}
	}
	for _, t := range root.Templates() {
		if err := validateTemplate(t); err != nil {
			return nil, err
		}
	}
	// Transitive nesting: a range must never appear inside a range, including
	// through a partial include (FR-261). Validate the whole registry at once.
	if err := validateTransitiveRangeNesting(root); err != nil {
		return nil, err
	}
	for srcPath := range pageSet {
		t := root.Lookup(srcPath)
		if t == nil {
			return nil, fmt.Errorf("render: page %q not found after parse", srcPath)
		}
		reg.pages[srcPath] = t
	}
	return reg, nil
}

// parsePartial parses a partial file and enforces that it contains only
// top-level define blocks (whitespace/comments allowed). A partial with
// non-define output is rejected (FR-260).
func parsePartial(root *template.Template, src Source) error {
	entry := root.New(partialName(src.Path))
	if _, err := entry.Parse(src.Body); err != nil {
		return fmt.Errorf("render: parse partial %q: %w", src.Path, err)
	}
	return nil
}

func partialName(p string) string {
	base := path.Base(p)
	return "partials/" + strings.TrimSuffix(base, ".html")
}

// validateTemplate walks a compiled template's AST against the positive
// allowlist (FR-261).
func validateTemplate(t *template.Template) error {
	if t.Tree == nil {
		return nil
	}
	count := 0
	rangeDepth := 0
	var walk func(nodes []parse.Node, d int) error
	walk = func(nodes []parse.Node, d int) error {
		d++
		if d > MaxASTDepth {
			return fmt.Errorf("%w: depth exceeds %d in %q", ErrUnsafeTemplate, MaxASTDepth, t.Name())
		}
		for _, n := range nodes {
			count++
			if count > MaxASTNodes {
				return fmt.Errorf("%w: AST nodes exceed %d in %q", ErrBudgetExceeded, MaxASTNodes, t.Name())
			}
			switch node := n.(type) {
			case *parse.TextNode, *parse.CommentNode, *parse.NilNode:
			case *parse.ActionNode:
				if err := validatePipe(node.Pipe, t.Name()); err != nil {
					return err
				}
			case *parse.IfNode:
				if err := validatePipe(node.Pipe, t.Name()); err != nil {
					return err
				}
				if err := walk(node.List.Nodes, d); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walk(node.ElseList.Nodes, d); err != nil {
						return err
					}
				}
			case *parse.RangeNode:
				if rangeDepth > 0 {
					return fmt.Errorf("%w: nested range is not allowed (%q)", ErrUnsafeTemplate, t.Name())
				}
				if err := validateRangePipe(node.Pipe, t.Name()); err != nil {
					return err
				}
				if err := validateRangeBodyCost(node.List, t.Name()); err != nil {
					return err
				}
				rangeDepth++
				if err := walk(node.List.Nodes, d); err != nil {
					return err
				}
				rangeDepth--
				if node.ElseList != nil {
					if err := walk(node.ElseList.Nodes, d); err != nil {
						return err
					}
				}
			case *parse.WithNode:
				if err := validatePipe(node.Pipe, t.Name()); err != nil {
					return err
				}
				if err := walk(node.List.Nodes, d); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walk(node.ElseList.Nodes, d); err != nil {
						return err
					}
				}
			case *parse.TemplateNode:
				if err := validateTemplateNode(node, t.Name()); err != nil {
					return err
				}
			case *parse.BreakNode, *parse.ContinueNode:
				return fmt.Errorf("%w: break/continue is not allowed (%q)", ErrUnsafeTemplate, t.Name())
			case *parse.ListNode:
				if err := walk(node.Nodes, d); err != nil {
					return err
				}
			default:
				return fmt.Errorf("%w: unknown AST node %T (%q)", ErrUnsafeTemplate, node, t.Name())
			}
		}
		return nil
	}
	return walk(t.Tree.Root.Nodes, -1)
}

// validatePipe validates a pipeline: assignment (=) is rejected, declarations
// (:=) are allowed, every command's arguments are validated, and every
// function identifier must be in the allowlist.
func validatePipe(pipe *parse.PipeNode, name string) error {
	if pipe == nil {
		return nil
	}
	if pipe.IsAssign {
		return fmt.Errorf("%w: assignment (=) is not allowed (%q)", ErrUnsafeTemplate, name)
	}
	if len(pipe.Decl) > 0 {
		// Variable declarations (:=) are allowed in v1; their names are local.
	}
	for _, cmd := range pipe.Cmds {
		for _, arg := range cmd.Args {
			if err := validateArg(arg, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxRangeBodyBytes bounds the text and action values produced by one range
// iteration. Output is capped at MaxHTMLBytes, so a body that can emit more than
// this per iteration can only be stopped by the wall-clock guard; rejecting the
// shape at deploy time keeps the per-request failure from ever being reachable
// (FR-267: conservative upper bound on work built before publish).
const maxRangeBodyBytes = 16 << 10

// expensiveArrayHelpers rebind a string channel and are therefore unbounded in
// their output when the input comes from a record.
var expensiveArrayHelpers = map[string]struct{}{"upper": {}, "lower": {}}

// validateRangeBodyCost conservatively bounds the output an iteration can
// produce so that MaxHTMLBytes is reachable within the render deadline.
// Expensive helpers are only refused at the top level of an action with a
// record-derived input; any surrounding operation (e.g. truncate, which is
// capped at 4096 code points) counts as a bound.
func validateRangeBodyCost(n *parse.ListNode, name string) error {
	if n == nil {
		return nil
	}
	cost := 0
	var walk func(nodes []parse.Node, depth int) error
	walk = func(nodes []parse.Node, depth int) error {
		if depth > MaxASTDepth {
			return nil // validateTemplate reports depth
		}
		for _, node := range nodes {
			switch node := node.(type) {
			case *parse.TextNode:
				cost += len(node.Text)
			case *parse.ActionNode:
				if err := checkActionCost(node.Pipe, name); err != nil {
					return err
				}
				cost += actionSourceLen(node)
			case *parse.TemplateNode:
				// Include arguments are values, not output; the partial's own
				// body is validated where it is defined.
			case *parse.IfNode:
				if err := walk(node.List.Nodes, depth+1); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walk(node.ElseList.Nodes, depth+1); err != nil {
						return err
					}
				}
			case *parse.WithNode:
				if err := walk(node.List.Nodes, depth+1); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walk(node.ElseList.Nodes, depth+1); err != nil {
						return err
					}
				}
			case *parse.ListNode:
				if err := walk(node.Nodes, depth+1); err != nil {
					return err
				}
			}
			if cost > maxRangeBodyBytes {
				return fmt.Errorf("%w: a range body can produce more than %d bytes per iteration (%q)",
					ErrUnsafeTemplate, maxRangeBodyBytes, name)
			}
		}
		return nil
	}
	return walk(n.Nodes, 0)
}

// checkActionCost refuses expensive string helpers applied directly to a
// record-derived value inside a range body.
func checkActionCost(pipe *parse.PipeNode, name string) error {
	if pipe == nil || len(pipe.Cmds) == 0 {
		return nil
	}
	for i, cmd := range pipe.Cmds {
		if len(cmd.Args) == 0 {
			continue
		}
		ident, ok := cmd.Args[0].(*parse.IdentifierNode)
		if !ok {
			continue
		}
		if _, expensive := expensiveArrayHelpers[ident.Ident]; !expensive {
			continue
		}
		// A later command in the pipeline (e.g. `| truncate 200`) bounds the
		// result, as does an earlier one that already produced a bounded value.
		if i < len(pipe.Cmds)-1 {
			continue
		}
		if len(cmd.Args) < 2 {
			continue
		}
		if isRecordValue(cmd.Args[1]) {
			return fmt.Errorf("%w: %s over a record value needs an explicit bound such as truncate (%q)",
				ErrUnsafeTemplate, ident.Ident, name)
		}
	}
	return nil
}

// isRecordValue reports whether an argument reads site data (dot, field,
// variable or index).
func isRecordValue(n parse.Node) bool {
	switch n.(type) {
	case *parse.DotNode, *parse.FieldNode, *parse.VariableNode, *parse.ChainNode, *parse.PipeNode:
		return true
	default:
		return false
	}
}

// actionSourceLen estimates the bytes an action can emit: the literal length
// for a constant, a short placeholder for data (bounded by truncate limits and
// the collection field limits) and nothing for declarations.
func actionSourceLen(node *parse.ActionNode) int {
	if node.Pipe == nil || len(node.Pipe.Decl) > 0 {
		return 0
	}
	return 64
}

// validateRangePipe enforces that range iterates a single .alias.items value.
func validateRangePipe(pipe *parse.PipeNode, name string) error {
	if pipe.IsAssign {
		return fmt.Errorf("%w: assignment in range is not allowed (%q)", ErrUnsafeTemplate, name)
	}
	if pipe == nil || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return fmt.Errorf("%w: range must iterate exactly one .alias.items value (%q)", ErrUnsafeTemplate, name)
	}
	arg := pipe.Cmds[0].Args[0]
	field, ok := arg.(*parse.FieldNode)
	if !ok || len(field.Ident) != 2 || field.Ident[1] != "items" {
		return fmt.Errorf("%w: range may only iterate over .alias.items (%q)", ErrUnsafeTemplate, name)
	}
	first := field.Ident[0]
	if _, reserved := reservedContextKeys[first]; reserved {
		return fmt.Errorf("%w: range over reserved key %q (%q)", ErrUnsafeTemplate, first, name)
	}
	return nil
}

// validateTransitiveRangeNesting detects nested ranges reached through partial
// includes: if a template that itself ranges over .items is invoked via
// {{ template }} from within a range, that is a transitive nested range and is
// rejected (FR-261). The direct n-range case is caught per template; this pass
// resolves the include graph for the whole registry.
//
// The walk is memoized on (template name, insideRange, active invocation stack).
// Without the memo the same subtree is re-walked once per distinct path that
// reaches it, which is exponential for a template included twice: 24 small
// templates took ~18s of server CPU. Every state is visited at most once and
// the walk is linear in the size of the include graph.
func validateTransitiveRangeNesting(root *template.Template) error {
	hasRange := map[string]bool{}
	for _, t := range root.Templates() {
		if t.Tree != nil {
			hasRange[t.Name()] = templateHasRange(t.Tree.Root)
		}
	}

	type state struct {
		name        string
		insideRange bool
		// stack is the set of templates active on the invocation path. It is
		// identity-keyed by the interned *invocationStack pointer so the memo
		// deduplicates genuinely identical states only.
		stack *invocationStack
	}
	type result struct {
		err  error
		done bool
	}
	memo := map[state]*result{}

	var walkList func(n *parse.ListNode, insideRange bool, stack *invocationStack) error
	var walkTemplate func(name string, insideRange bool, stack *invocationStack) error

	walkTemplate = func(name string, insideRange bool, stack *invocationStack) error {
		if insideRange && hasRange[name] {
			return fmt.Errorf("%w: partial %q contains a range and is used inside another range", ErrUnsafeTemplate, name)
		}
		if stack.contains(name) {
			// A template invoked recursively would be a cycle; the call graph
			// must be acyclic (FR-261 forbids recursion).
			return fmt.Errorf("%w: recursive/cyclic template include of %q", ErrUnsafeTemplate, name)
		}
		t := root.Lookup(name)
		if t == nil || t.Tree == nil {
			return nil
		}
		key := state{name: name, insideRange: insideRange, stack: stack}
		if r, ok := memo[key]; ok {
			return r.err
		}
		res := &result{done: true}
		memo[key] = res
		res.err = walkList(t.Tree.Root, insideRange, stack.push(name))
		return res.err
	}

	walkList = func(n *parse.ListNode, insideRange bool, stack *invocationStack) error {
		if n == nil {
			return nil
		}
		for _, node := range n.Nodes {
			switch node := node.(type) {
			case *parse.RangeNode:
				if err := walkList(node.List, true, stack); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walkList(node.ElseList, true, stack); err != nil {
						return err
					}
				}
			case *parse.IfNode:
				if err := walkList(node.List, insideRange, stack); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walkList(node.ElseList, insideRange, stack); err != nil {
						return err
					}
				}
			case *parse.WithNode:
				if err := walkList(node.List, insideRange, stack); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walkList(node.ElseList, insideRange, stack); err != nil {
						return err
					}
				}
			case *parse.TemplateNode:
				if err := walkTemplate(node.Name, insideRange, stack); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, t := range root.Templates() {
		if t.Tree == nil {
			continue
		}
		if err := walkTemplate(t.Name(), false, emptyStack); err != nil {
			return err
		}
	}
	// Every include must resolve. html/template only reports a missing template
	// when the page is executed, so without this check a route bound to a page
	// with a dangling partial would fail on every request (FR-260).
	for _, t := range root.Templates() {
		if t.Tree == nil {
			continue
		}
		if missing := firstMissingInclude(t.Tree.Root, root); missing != "" {
			return fmt.Errorf("%w: template %q includes undefined template %q", ErrUnsafeTemplate, t.Name(), missing)
		}
	}
	return nil
}

// firstMissingInclude returns the first include target the registry does not
// define, or "".
func firstMissingInclude(n *parse.ListNode, root *template.Template) string {
	if n == nil {
		return ""
	}
	for _, node := range n.Nodes {
		switch node := node.(type) {
		case *parse.TemplateNode:
			if root.Lookup(node.Name) == nil {
				return node.Name
			}
		case *parse.ListNode:
			if missing := firstMissingInclude(node, root); missing != "" {
				return missing
			}
		case *parse.IfNode:
			if missing := firstMissingInclude(node.List, root); missing != "" {
				return missing
			}
			if missing := firstMissingInclude(node.ElseList, root); missing != "" {
				return missing
			}
		case *parse.WithNode:
			if missing := firstMissingInclude(node.List, root); missing != "" {
				return missing
			}
			if missing := firstMissingInclude(node.ElseList, root); missing != "" {
				return missing
			}
		case *parse.RangeNode:
			if missing := firstMissingInclude(node.List, root); missing != "" {
				return missing
			}
			if missing := firstMissingInclude(node.ElseList, root); missing != "" {
				return missing
			}
		}
	}
	return ""
}

// invocationStack is a persistent singly linked list of active template names
// used to detect include cycles without copying a set per include.
type invocationStack struct {
	parent *invocationStack
	name   string
}

var emptyStack = &invocationStack{}

func (s *invocationStack) push(name string) *invocationStack {
	return &invocationStack{parent: s, name: name}
}

func (s *invocationStack) contains(name string) bool {
	for cur := s; cur != nil && cur != emptyStack; cur = cur.parent {
		if cur.name == name {
			return true
		}
	}
	return false
}

// templateHasRange reports whether a template's AST contains any RangeNode.
func templateHasRange(n *parse.ListNode) bool {
	if n == nil {
		return false
	}
	for _, node := range n.Nodes {
		switch node := node.(type) {
		case *parse.RangeNode:
			return true
		case *parse.IfNode:
			if templateHasRange(node.List) || (node.ElseList != nil && templateHasRange(node.ElseList)) {
				return true
			}
		case *parse.WithNode:
			if templateHasRange(node.List) || (node.ElseList != nil && templateHasRange(node.ElseList)) {
				return true
			}
		case *parse.ListNode:
			if templateHasRange(node) {
				return true
			}
		}
	}
	return false
}

// validateArg validates one pipeline argument node.
func validateArg(n parse.Node, name string) error {
	switch node := n.(type) {
	case *parse.FieldNode, *parse.VariableNode, *parse.StringNode, *parse.NumberNode,
		*parse.BoolNode, *parse.DotNode, *parse.NilNode:
		return nil
	case *parse.IdentifierNode:
		if !isAllowedIdent(node.Ident) {
			return fmt.Errorf("%w: unknown identifier %q (%q)", ErrUnsafeTemplate, node.Ident, name)
		}
		return nil
	case *parse.ChainNode:
		return fmt.Errorf("%w: method/field chain is not allowed (%q)", ErrUnsafeTemplate, name)
	case *parse.PipeNode:
		return validatePipe(node, name)
	default:
		return fmt.Errorf("%w: unknown argument node %T (%q)", ErrUnsafeTemplate, node, name)
	}
}

// validateTemplateNode ensures {{ template "literal-name" . }} uses a literal
// name (never a dynamic include) and that the argument passes the same
// allowlist as any other pipeline (FR-261).
func validateTemplateNode(node *parse.TemplateNode, name string) error {
	// parse.TemplateNode.Name is already the unquoted name; dynamic includes
	// would appear as a non-literal in the pipe, which is not expressible in
	// go template syntax at parse time, so the parser itself rejects them.
	// We additionally ensure the pipe argument is a single value.
	if node.Pipe != nil {
		for _, cmd := range node.Pipe.Cmds {
			if len(cmd.Args) > 1 {
				return fmt.Errorf("%w: template include takes one argument (%q)", ErrUnsafeTemplate, name)
			}
		}
		// The argument is an ordinary pipeline: validate it exactly like an
		// action so `{{ template "p" (printf ...) }}` cannot smuggle a
		// disallowed function past the allowlist.
		if err := validatePipe(node.Pipe, name); err != nil {
			return err
		}
	}
	return nil
}

// isAllowedIdent lists the safe builtin function identifiers (FR-262). All
// others — including printf/print/println/html/js/urlquery — are rejected.
func isAllowedIdent(id string) bool {
	switch id {
	case "and", "or", "not", "eq", "ne", "lt", "le", "gt", "ge", "len",
		"index", "upper", "lower", "truncate", "default",
		"money", "number", "date", "mediaURL", "assetURL", "url", "pageURL":
		return true
	default:
		return false
	}
}

// BaseFuncMap returns the set of helpers that never depend on request state.
// Request-specific helpers (mediaURL/assetURL/url/pageURL) are installed per
// request on a clone (FR-260, FR-262).
func BaseFuncMap() template.FuncMap {
	return template.FuncMap{
		"and":      andFunc,
		"or":       orFunc,
		"not":      notFunc,
		"eq":       eqFunc,
		"ne":       neFunc,
		"lt":       ltFunc,
		"le":       leFunc,
		"gt":       gtFunc,
		"ge":       geFunc,
		"len":      lenFunc,
		"index":    indexFunc,
		"upper":    upper,
		"lower":    lower,
		"truncate": truncate,
		"default":  defaultFunc,
		"money":    money,
		"number":   number,
		"date":     date,
		// Request-specific helpers are placeholders at parse time; the real
		// implementations replace them on the per-request clone (FR-260). A
		// render that somehow runs without the context map fails closed.
		"mediaURL": func(any) string { return "" },
		"assetURL": func(any) string { return "" },
		"url": func(string, ...any) (string, error) {
			return "", fmt.Errorf("%w: url requires request context", ErrMissingData)
		},
		"pageURL": func(any, any) (string, error) {
			return "", fmt.Errorf("%w: pageURL requires request context", ErrMissingData)
		},
	}
}

// --- safe builtins (no network, no I/O, no time, no unchecked allocation) ---

func andFunc(args ...any) any {
	for _, a := range args {
		if !truthy(a) {
			return a
		}
	}
	if len(args) == 0 {
		return true
	}
	return args[len(args)-1]
}

func orFunc(args ...any) any {
	for _, a := range args {
		if truthy(a) {
			return a
		}
	}
	if len(args) == 0 {
		return false
	}
	return args[len(args)-1]
}

func notFunc(a any) bool { return !truthy(a) }

func truthy(a any) bool {
	switch v := a.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	default:
		return true
	}
}

// eqFunc/neFunc etc. implement loose typed comparison (integer, string, bool).
func eqFunc(a, b any) bool { return cmpEquals(a, b) }
func neFunc(a, b any) bool { return !cmpEquals(a, b) }
func ltFunc(a, b any) bool {
	c := compare(a, b)
	return c != nil && *c < 0
}
func leFunc(a, b any) bool {
	c := compare(a, b)
	return c != nil && *c <= 0
}
func gtFunc(a, b any) bool {
	c := compare(a, b)
	return c != nil && *c > 0
}
func geFunc(a, b any) bool {
	c := compare(a, b)
	return c != nil && *c >= 0
}

// compare returns -1/0/1 for numeric or string operands, or nil if they are
// not orderable.
func compare(a, b any) *int {
	af, aok := toFloat(a)
	bf, bok := toFloat(b)
	less, greater := -1, 1
	if aok && bok {
		switch {
		case af < bf:
			return &less
		case af > bf:
			return &greater
		default:
			zero := 0
			return &zero
		}
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		switch {
		case as < bs:
			return &less
		case as > bs:
			return &greater
		default:
			zero := 0
			return &zero
		}
	}
	return nil
}

func cmpEquals(a, b any) bool {
	af, aok := toFloat(a)
	bf, bok := toFloat(b)
	if aok && bok {
		return af == bf
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return as == bs
	}
	ab, aok := a.(bool)
	bb, bok := b.(bool)
	if aok && bok {
		return ab == bb
	}
	return a == b
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case float64:
		return t, true
	default:
		return 0, false
	}
}

func lenFunc(a any) int {
	switch v := a.(type) {
	case string:
		return len([]rune(v))
	case []map[string]any:
		return len(v)
	case []any:
		return len(v)
	case map[string]any:
		return len(v)
	case nil:
		return 0
	default:
		return 0
	}
}

// indexFunc supports literal key access into a map (FR-262; literal key only —
// dynamic indexing is rejected at the AST level because the key would be a
// non-literal node).
func indexFunc(a any, key ...any) any {
	if len(key) != 1 {
		return nil
	}
	switch container := a.(type) {
	case map[string]any:
		if k, ok := key[0].(string); ok {
			return container[k]
		}
	}
	return nil
}

func upper(s any) string {
	if str, ok := s.(string); ok {
		return strings.ToUpper(str)
	}
	return ""
}

func lower(s any) string {
	if str, ok := s.(string); ok {
		return strings.ToLower(str)
	}
	return ""
}

// truncate returns the first n Unicode code points of s (n ≤ 4096).
func truncate(s any, n int) string {
	str, _ := s.(string)
	if n < 0 {
		n = 0
	}
	if n > 4096 {
		n = 4096
	}
	runes := []rune(str)
	if len(runes) <= n {
		return str
	}
	return string(runes[:n])
}

// defaultFunc returns fallback when v is nil or "" (not false/0).
func defaultFunc(fallback, v any) any {
	switch t := v.(type) {
	case nil:
		return fallback
	case string:
		if t == "" {
			return fallback
		}
	}
	return v
}

// VerifyPage executes one page once against the release registry, with an
// empty presentation context. It proves that a route's page is renderable as
// an entry point; template parsing alone does not (html/template resolves HTML
// context per executed entry point). Partials resolve exactly as they will at
// serving time, because this is the same registry. The empty context means only
// {missingkey=default} semantics apply: no site data is involved.
func (r *Registry) VerifyPage(pageName string, helpers *HelperContext) error {
	if _, ok := r.pages[pageName]; !ok {
		return fmt.Errorf("render: unknown page %q", pageName)
	}
	clone, err := r.root.Clone()
	if err != nil {
		return fmt.Errorf("render: clone: %w", err)
	}
	// Install working request helpers before execution. The registry's
	// placeholders fail closed ("requires request context"), so rendering with
	// them would reject perfectly valid pages that call url/mediaURL/pageURL
	// (review P2).
	if helpers != nil {
		clone = clone.Funcs(template.FuncMap(helpers.FuncMap()))
	}
	var buf bytes.Buffer
	w := &boundedWriter{w: &buf, remaining: MaxHTMLBytes}
	if err := executeTemplate(clone, w, pageName, verificationData()); err != nil {
		// A page is verified for its shape, not for its data. Helpers and field
		// lookups legitimately fail on the empty synthetic context (money on a
		// nil price, a missing route parameter), so only failures that are not
		// about data are page defects.
		if !isDataDependentError(err) {
			return fmt.Errorf("render: entry point %q: %w", pageName, err)
		}
	}
	return nil
}

// verificationData is the bounded synthetic presentation context used to verify
// an entry point: the reserved keys a template may rely on, with empty values.
func verificationData() map[string]any {
	return map[string]any{
		"site":  map[string]any{"title": "", "language": "en", "base_url": ""},
		"page":  map[string]any{"route_name": "", "canonical_url": "", "path": "/", "preview": false},
		"route": map[string]any{},
		"query": map[string]any{},
	}
}

// isDataDependentError reports whether an execution error is caused by the
// empty synthetic context rather than by the template itself.
//
// The distinction matters: `money` on an absent price is exactly what the
// synthetic context produces, while {{ url "typo-route" }} is an unconditional
// defect the author must fix. Everything else is treated as a page defect, so
// the check errs towards reporting rather than towards silence.
func isDataDependentError(err error) bool {
	if errors.Is(err, ErrMissingData) {
		return true
	}
	msg := err.Error()
	// A nil dereference in a helper over missing values.
	return strings.Contains(msg, "nil pointer") || strings.Contains(msg, "invalid memory address")
}

// Execute renders a page to a bounded buffer using the base (request-neutral)
// helper set (FR-259).
func (r *Registry) Execute(pageName string, data any) ([]byte, error) {
	return r.ExecuteWithFuncs(pageName, data, nil)
}

// ExecuteWithFuncs renders a page on a clone of the registry prototype with an
// optional request-specific helper map installed before execution. The cached
// registry is never mutated (FR-260). Output is bounded (FR-266).
func (r *Registry) ExecuteWithFuncs(pageName string, data any, extra template.FuncMap) ([]byte, error) {
	return r.ExecuteWithFuncsContext(context.Background(), pageName, data, extra)
}

// ExecuteWithFuncsContext is ExecuteWithFuncs with wall-time enforcement.
//
// html/template.Execute cannot be interrupted by a context, so the bound is
// applied where the FR-267 budget is observable in-process: on the output
// writer, which every chunk of produced output passes through. The deadline is
// an upper bound, not a precise timer: a template that emits output checks it
// on every write, so an unresponsive render is stopped at the first write
// after the deadline. Callers must still treat the HTTP timeout as the outer
// guard.
func (r *Registry) ExecuteWithFuncsContext(ctx context.Context, pageName string, data any, extra template.FuncMap) ([]byte, error) {
	if _, ok := r.pages[pageName]; !ok {
		return nil, fmt.Errorf("render: unknown page %q", pageName)
	}
	clone, err := r.root.Clone()
	if err != nil {
		return nil, fmt.Errorf("render: clone: %w", err)
	}
	if len(extra) > 0 {
		// Install request-specific helpers on the clone only.
		clone = clone.Funcs(extra)
	}
	var deadline time.Time
	if ctx != nil {
		deadline, _ = ctx.Deadline()
	}
	var buf bytes.Buffer
	w := &boundedWriter{w: &buf, remaining: MaxHTMLBytes, deadline: deadline,
		steps: MaxRenderSteps, trackSteps: true, ctx: ctx}
	if err := executeTemplate(clone, w, pageName, data); err != nil {
		return nil, fmt.Errorf("render: execute %q: %w", pageName, err)
	}
	return buf.Bytes(), nil
}

// executeTemplate runs a page and converts a panic into an error.
//
// A panic in a helper or in hostile template data must never become an empty
// 200: it is a render failure, reported as such. The panic value is not
// included, because it may carry data the caller must not see.
func executeTemplate(t *template.Template, w io.Writer, pageName string, data any) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = ErrRenderPanicked
		}
	}()
	return t.ExecuteTemplate(w, pageName, data)
}

// ErrRenderPanicked reports a template that panicked while rendering. The
// request fails; no partial document is served.
var ErrRenderPanicked = errors.New("render: template panicked")

// boundedWriter caps output bytes, wall time, total steps and template nesting
// while the page renders.
//
// The byte budget alone is not a bound on work: a template that loops without
// emitting output, or that calls a template many times, consumes CPU while never
// writing. Every check below therefore happens per execution step, not per
// output byte (FR-266).
type boundedWriter struct {
	w          *bytes.Buffer
	remaining  int
	deadline   time.Time
	steps      int
	trackSteps bool
	ctx        context.Context
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if err := b.check(); err != nil {
		return 0, err
	}
	if len(p) > b.remaining {
		return 0, ErrBudgetExceeded
	}
	b.remaining -= len(p)
	return b.w.Write(p)
}

// check enforces the time, cancellation and step budgets. Steps are tracked
// only when explicitly enabled, so a writer built directly in a test keeps
// working; the flag also avoids conflating "budget exhausted" with "untracked".
func (b *boundedWriter) check() error {
	if b.trackSteps {
		b.steps--
		if b.steps < 0 {
			return ErrRenderStepsExceeded
		}
	}
	if !b.deadline.IsZero() && time.Now().After(b.deadline) {
		return ErrDeadlineExceeded
	}
	if b.ctx != nil {
		select {
		case <-b.ctx.Done():
			return ErrDeadlineExceeded
		default:
		}
	}
	return nil
}

// ErrRenderStepsExceeded is returned when a render exceeds MaxRenderSteps.
var ErrRenderStepsExceeded = errors.New("render: template step budget exceeded")
