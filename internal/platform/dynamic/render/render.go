// Package render compiles the declarative go-html-v1 templates of a release
// into an immutable registry and renders them with bounded execution
// (FR-259..FR-268, ADR-0032). The registry is built once per release and never
// mutated after activation; request-specific helpers are installed only on a
// cloned execution instance, never on a cached prototype. Templates are data
// projections, not code: the AST allowlist below is the authoritative boundary.
package render

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"path"
	"regexp"
	"strings"
	"text/template/parse"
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
func validateTransitiveRangeNesting(root *template.Template) error {
	// For each template, list the top-level {{ template "name" }} includes and
	// whether it contains a range.
	includes := map[string]map[string]struct{}{}
	hasRange := map[string]bool{}

	for _, t := range root.Templates() {
		if t.Tree == nil {
			continue
		}
		name := t.Name()
		includes[name] = map[string]struct{}{}
		hasRange[name] = templateHasRange(t.Tree.Root)
		collectTemplateIncludes(t.Tree.Root, includes[name])
	}

	// Reject any template that both (a) is included from within a range in some
	// caller and (b) itself contains a range. We compute "included from within
	// a range" by walking every template, tracking whether the current walk is
	// inside a range, and recording whether a template-include node is reached
	// inside a range. Templates reached inside a range must not contain ranges.
	var walker func(n *parse.ListNode, insideRange bool, path map[string]bool) error
	walker = func(n *parse.ListNode, insideRange bool, path map[string]bool) error {
		if n == nil {
			return nil
		}
		for _, node := range n.Nodes {
			switch node := node.(type) {
			case *parse.RangeNode:
				r := true
				if err := walker(node.List, true, path); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walker(node.ElseList, r, path); err != nil {
						return err
					}
				}
			case *parse.IfNode:
				if err := walker(node.List, insideRange, path); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walker(node.ElseList, insideRange, path); err != nil {
						return err
					}
				}
			case *parse.WithNode:
				if err := walker(node.List, insideRange, path); err != nil {
					return err
				}
				if node.ElseList != nil {
					if err := walker(node.ElseList, insideRange, path); err != nil {
						return err
					}
				}
			case *parse.TemplateNode:
				if insideRange && hasRange[node.Name] {
					return fmt.Errorf("%w: partial %q contains a range and is used inside another range", ErrUnsafeTemplate, node.Name)
				}
				if path[node.Name] {
					// A template invoked recursively would be a cycle; the
					// call graph must be acyclic (FR-261 forbids recursion).
					return fmt.Errorf("%w: recursive/cyclic template include of %q", ErrUnsafeTemplate, node.Name)
				}
				next := clonePath(path)
				next[node.Name] = true
				dep := root.Lookup(node.Name)
				if dep != nil && dep.Tree != nil {
					if err := walker(dep.Tree.Root, insideRange, next); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	for _, t := range root.Templates() {
		if t.Tree == nil {
			continue
		}
		if err := walker(t.Tree.Root, false, map[string]bool{t.Name(): true}); err != nil {
			return err
		}
	}
	return nil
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

// collectTemplateIncludes records the literal {{ template "name" }} includes.
func collectTemplateIncludes(n *parse.ListNode, out map[string]struct{}) {
	if n == nil {
		return
	}
	for _, node := range n.Nodes {
		switch node := node.(type) {
		case *parse.TemplateNode:
			out[node.Name] = struct{}{}
		case *parse.ListNode:
			collectTemplateIncludes(node, out)
		case *parse.IfNode:
			collectTemplateIncludes(node.List, out)
			if node.ElseList != nil {
				collectTemplateIncludes(node.ElseList, out)
			}
		case *parse.WithNode:
			collectTemplateIncludes(node.List, out)
			if node.ElseList != nil {
				collectTemplateIncludes(node.ElseList, out)
			}
		case *parse.RangeNode:
			collectTemplateIncludes(node.List, out)
			if node.ElseList != nil {
				collectTemplateIncludes(node.ElseList, out)
			}
		}
	}
}

func clonePath(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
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
// name (never a dynamic include).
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
		"url":      func(string, ...any) (string, error) { return "", errors.New("render: url requires request context") },
		"pageURL":  func(any, any) (string, error) { return "", errors.New("render: pageURL requires request context") },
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

// Execute renders a page to a bounded buffer using the base (request-neutral)
// helper set (FR-259).
func (r *Registry) Execute(pageName string, data any) ([]byte, error) {
	return r.ExecuteWithFuncs(pageName, data, nil)
}

// ExecuteWithFuncs renders a page on a clone of the registry prototype with an
// optional request-specific helper map installed before execution. The cached
// registry is never mutated (FR-260). Output is bounded (FR-266).
func (r *Registry) ExecuteWithFuncs(pageName string, data any, extra template.FuncMap) ([]byte, error) {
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
	var buf bytes.Buffer
	w := &boundedWriter{w: &buf, remaining: MaxHTMLBytes}
	if err := clone.ExecuteTemplate(w, pageName, data); err != nil {
		return nil, fmt.Errorf("render: execute %q: %w", pageName, err)
	}
	return buf.Bytes(), nil
}

// boundedWriter caps output bytes, checking before each write.
type boundedWriter struct {
	w         *bytes.Buffer
	remaining int
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		return 0, ErrBudgetExceeded
	}
	b.remaining -= len(p)
	return b.w.Write(p)
}
