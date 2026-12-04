//go:generate go run ./cmd/genblob

package danmuji

import (
	"fmt"
	gotreesitter "github.com/odvcencio/gotreesitter"
	"go/format"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Package-level cached language and expectation map to avoid regenerating on every call.
var (
	danmujiLangOnce           sync.Once
	danmujiLangCached         *gotreesitter.Language
	danmujiLangErr            error
	danmujiExpectationsCached map[string]*ProductionExpectations
)

func getDanmujiLanguage() (*gotreesitter.Language, error) {
	danmujiLangOnce.Do(func() {
		g := DanmujiGrammar()
		danmujiExpectationsCached = buildExpectationMap(g)

		blob, err := loadEmbeddedLanguageBlob(g)
		if err != nil {
			danmujiLangErr = fmt.Errorf("load embedded language blob: %w", err)
			return
		}

		danmujiLangCached, danmujiLangErr = LoadLanguageBlob(blob)
	})
	return danmujiLangCached, danmujiLangErr
}

func parseCheckedSource(source []byte, sourceFile string) (*gotreesitter.Tree, *gotreesitter.Language, error) {
	lang, err := getDanmujiLanguage()
	if err != nil {
		return nil, nil, fmt.Errorf("load danmuji language: %w", err)
	}

	parser := gotreesitter.NewParser(lang)
	tree, err := parser.Parse(source)
	if err != nil {
		tree.Release()
		return nil, nil, fmt.Errorf("parse: %w", err)
	}

	root := tree.RootNode()
	if root == nil || tree.ParseStoppedEarly() {
		tree.Release()
		return nil, nil, fmt.Errorf("parser stopped before reading the complete Danmuji source")
	}
	if root.HasErrorOrMissing() {
		message := FormatParseError(source, root, lang, sourceFile, danmujiExpectationsCached)
		tree.Release()
		return nil, nil, fmt.Errorf("%s", message)
	}
	// A clean HasError() is not proof the whole file made it into the tree:
	// some inputs (an unbalanced brace, for example) make the parser
	// silently resync a few tokens later, dropping everything in between
	// with no ERROR/MISSING node to show for it. Verify byte coverage
	// explicitly rather than trusting HasError() alone.
	if err := CheckTreeCoversSource(source, root, lang, sourceFile); err != nil {
		tree.Release()
		return nil, nil, err
	}
	return tree, lang, nil
}

// TranspileOptions controls optional transpiler behavior.
type TranspileOptions struct {
	SourceFile string
	Debug      bool
}

// TranspileDanmuji parses a .dmj source file and emits valid Go test code.
func TranspileDanmuji(source []byte, opts TranspileOptions) (string, error) {
	tree, lang, err := parseCheckedSource(source, opts.SourceFile)
	if err != nil {
		return "", err
	}
	defer tree.Release()
	root := tree.RootNode()

	tr := &dmjTranspiler{
		src:                      source,
		lang:                     lang,
		testVar:                  "t",
		httpTestHelpersRequested: strings.Contains(string(source), "danmujiHTTP."),
		wsTestHelpersRequested:   strings.Contains(string(source), "danmujiWS."),
		grpcTestHelpersRequested: strings.Contains(string(source), "danmujiGRPC."),
		sourceFile:               opts.SourceFile,
		emitLineDirectives:       opts.SourceFile != "" && !opts.Debug,
	}
	// First pass: collect package-level declarations (mocks)
	tr.collectTopLevel(root)
	tr.validateFactoryUsage()
	if err := tr.semanticError(); err != nil {
		return "", err
	}
	// Second pass: emit the code
	output := tr.emit(root)
	if err := tr.semanticError(); err != nil {
		return "", err
	}
	output = tr.injectBuildConstraints(output)

	// Inject all collected imports
	output = tr.injectImports(output)

	// Run the output through go/format before real //line directives exist
	// in it. At this point every DMJLINE marker is still an ordinary block
	// comment (see lineDirective's doc comment), so gofmt is free to
	// reindent/reflow the file however it likes — including that comment —
	// without breaking anything. Doing this here, rather than never (the
	// previous behavior), is what makes danmuji's own generated _test.go
	// files gofmt-clean.
	formatted, fmtErr := format.Source([]byte(output))
	if fmtErr != nil {
		return "", fmt.Errorf("generated invalid Go source (this is a danmuji bug, not a problem with your .dmj file): %w\n\n%s", fmtErr, output)
	}
	output = string(formatted)

	// Replace DMJLINE placeholders with real //line directives now that
	// formatting is done, so nothing downstream can reindent them away
	// from column 1 — the Go toolchain only honors a //line directive
	// that starts at the beginning of its line.
	if tr.emitLineDirectives {
		output = resolveLineDirectives(output)
	}

	return output, nil
}

var signalNamePattern = regexp.MustCompile(`^SIG[A-Z0-9]+$`)

// ---------------------------------------------------------------------------
// Transpiler state
// ---------------------------------------------------------------------------

type dmjTranspiler struct {
	src     []byte
	lang    *gotreesitter.Language
	testVar string // "t" for tests, "b" for benchmarks
	// Whether the source references danmujiHTTP helper methods.
	httpTestHelpersRequested bool
	// Whether the source references danmujiWS helper methods.
	wsTestHelpersRequested bool
	// Whether the source references danmujiGRPC helper methods.
	grpcTestHelpersRequested bool
	// Source file path for //line directives.
	sourceFile string
	// Whether to emit //line directives (true when sourceFile != "" && !Debug).
	emitLineDirectives bool
	// Package-level mock declarations collected during first pass.
	// These are emitted before the test function that contained them.
	mockDecls []string
	// Set of package-level declaration bodies already collected for this file.
	packageDeclSeen map[string]bool
	// DSL-only factory declarations collected during the first pass.
	factories map[string]*factoryDefinition
	// Set of mock_declaration nodes (by start byte) that have been collected
	// so emit() can skip emitting them inline.
	collectedMockStarts map[uint32]bool
	// Set of factory_declaration nodes (by start byte) that have been collected
	// so emit() can skip emitting them inline.
	collectedFactoryStarts map[uint32]bool
	// build expressions to validate after all factories have been collected.
	pendingBuilds []*gotreesitter.Node
	// Collected imports (deduped by package path).
	neededImports map[string]bool
	// Whether we are inside an exec block (for special identifier translation).
	inExecBlock bool
	// Whether generated subtests should auto-call t.Parallel().
	parallelizeSubtests bool
	// Whether we are emitting an eventually/consistently body where expect/reject
	// should be rendered as boolean conditions.
	inPollingBlock bool
	// Whether we are emitting a property block where expect/reject should be
	// rendered as boolean conditions.
	inPropertyBlock bool
	// Execution context for richer assertion messages.
	contextStack []string
	// Whether the Clock interface/fakeClock struct has been collected for package-level emission.
	fakeClockTypeCollected bool
	// Package-level type definitions for fake clock (emitted before test function).
	fakeClockTypeDecl string
	// One-time package-level helpers for polling assertions.
	pollingHelpersEmitted bool
	// One-time package-level helpers for await statements.
	awaitHelpersEmitted bool
	// Whether the syncBuffer type has been collected for package-level emission.
	syncBufferEmitted bool
	// Whether the danmujiHTTP helper set has been collected for package-level emission.
	httpTestHelpersEmitted bool
	// Whether the danmujiWS helper set has been collected for package-level emission.
	wsTestHelpersEmitted bool
	// Whether the danmujiGRPC helper set has been collected for package-level emission.
	grpcTestHelpersEmitted bool
	// Semantic diagnostics discovered during transpilation.
	semanticErrors []transpileDiagnostic
	// Test categories encountered in this file.
	fileCategories map[string]bool
	// Active outer before/after each hooks to inject into generated subtests.
	beforeEachHookContext []*gotreesitter.Node
	afterEachHookContext  []*gotreesitter.Node
}

type transpileDiagnostic struct {
	line    int
	message string
	hint    string
}

// addImport records a package path that should be injected into the import block.
func (t *dmjTranspiler) addImport(pkg string) {
	if t.neededImports == nil {
		t.neededImports = make(map[string]bool)
	}
	t.neededImports[pkg] = true
}

func (t *dmjTranspiler) appendPackageDecl(decl string) {
	if strings.TrimSpace(decl) == "" {
		return
	}
	if t.packageDeclSeen == nil {
		t.packageDeclSeen = make(map[string]bool)
	}
	if t.packageDeclSeen[decl] {
		return
	}
	t.packageDeclSeen[decl] = true
	t.mockDecls = append(t.mockDecls, decl)
}

func (t *dmjTranspiler) text(n *gotreesitter.Node) string {
	return string(t.src[n.StartByte():n.EndByte()])
}

func (t *dmjTranspiler) lineOf(n *gotreesitter.Node) int {
	return strings.Count(string(t.src[:n.StartByte()]), "\n") + 1
}

// lineDirective returns a placeholder marker for a //line directive. The actual
// //line directive is substituted after import injection (which uses go/format
// and would misplace //line comments). The placeholder is a valid Go comment so
// go/format preserves it verbatim.
func (t *dmjTranspiler) lineDirective(n *gotreesitter.Node) string {
	if !t.emitLineDirectives {
		return ""
	}
	return fmt.Sprintf("/*DMJLINE %s:%d*/\n", t.sourceFile, t.lineOf(n))
}

// resolveLineDirectives replaces all DMJLINE placeholder markers with real
// //line directives. Called after gofmt formatting so nothing downstream
// can reindent the result: the Go toolchain only honors a //line directive
// that starts at column 1 of its line (an indented "//line foo:N" is
// silently ignored, and failures report the generated file's own location
// instead). The regex anchors on ^ and consumes any leading horizontal
// whitespace along with the marker so the replacement always lands at the
// true start of the line, regardless of how deeply the marker itself was
// indented by the emitter or by gofmt.
func resolveLineDirectives(code string) string {
	re := regexp.MustCompile(`(?m)^[ \t]*/\*DMJLINE ([^*]+)\*/`)
	return re.ReplaceAllString(code, "//line $1")
}

func (t *dmjTranspiler) assertContextString() string {
	if len(t.contextStack) == 0 {
		return ""
	}
	return strings.Join(t.contextStack, " > ")
}

func (t *dmjTranspiler) pushContext(context string) {
	t.contextStack = append(t.contextStack, context)
}

func (t *dmjTranspiler) popContext() {
	if len(t.contextStack) == 0 {
		return
	}
	t.contextStack = t.contextStack[:len(t.contextStack)-1]
}

func (t *dmjTranspiler) addSemanticError(n *gotreesitter.Node, message, hint string) {
	line := 1
	if n != nil {
		line = t.lineOf(n)
	}
	t.semanticErrors = append(t.semanticErrors, transpileDiagnostic{
		line:    line,
		message: message,
		hint:    hint,
	})
}

// rejectMisplacedNode reports a semantic error for a DSL-only construct
// that only has emitter support when its owning emitter (e.g. emitBenchmark,
// emitLoad, emitProcess) walks its own children directly. The grammar
// accepts these node types as general statements (see grammar.go's
// dslStatement wiring into _statement) so they can be parsed anywhere a
// statement is valid, but every owning emitter consumes its children by
// hand instead of recursing through emit() — so a legitimately placed
// instance of one of these nodes NEVER reaches this generic emit()
// dispatch. Reaching it here always means the construct escaped its valid
// parent, and it must fail the build with file:line instead of silently
// vanishing (V1: `expect` inside `setup{}` used to compile clean and pass).
func (t *dmjTranspiler) rejectMisplacedNode(n *gotreesitter.Node, validParent, example string) string {
	nodeText := strings.TrimSpace(t.text(n))
	if len(nodeText) > 60 {
		nodeText = nodeText[:60] + "..."
	}
	t.addSemanticError(n,
		fmt.Sprintf("%q is only valid inside a %s block, not here: %q", t.nodeType(n), validParent, nodeText),
		example,
	)
	return ""
}

func (t *dmjTranspiler) semanticError() error {
	if len(t.semanticErrors) == 0 {
		return nil
	}

	var b strings.Builder
	for i, diag := range t.semanticErrors {
		if i > 0 {
			b.WriteString("\n")
		}
		location := fmt.Sprintf("danmuji:%d", diag.line)
		if t.sourceFile != "" {
			location = fmt.Sprintf("%s:%d", t.sourceFile, diag.line)
		}
		fmt.Fprintf(&b, "%s: %s", location, diag.message)
		if diag.hint != "" {
			fmt.Fprintf(&b, "\n   hint: %s", diag.hint)
		}
	}

	return fmt.Errorf("%s", b.String())
}

func (t *dmjTranspiler) expectFailureContext(prefix, rawText string, n *gotreesitter.Node) string {
	line := t.lineOf(n)
	context := t.assertContextString()
	trimmed := strings.TrimSpace(rawText)
	if context == "" {
		return strconv.Quote(fmt.Sprintf("danmuji:%d: %s (%s)", line, prefix, trimmed))
	}
	return strconv.Quote(fmt.Sprintf("danmuji:%d: %s | %s (%s)", line, context, prefix, trimmed))
}

func (t *dmjTranspiler) nodeType(n *gotreesitter.Node) string {
	return n.Type(t.lang)
}

func (t *dmjTranspiler) childByField(n *gotreesitter.Node, field string) *gotreesitter.Node {
	return n.ChildByFieldName(field, t.lang)
}

// ---------------------------------------------------------------------------
// First pass: collect mock declarations so they can be emitted at package level
// ---------------------------------------------------------------------------

func (t *dmjTranspiler) collectTopLevel(n *gotreesitter.Node) {
	if t.collectedMockStarts == nil {
		t.collectedMockStarts = make(map[uint32]bool)
	}
	if t.collectedFactoryStarts == nil {
		t.collectedFactoryStarts = make(map[uint32]bool)
	}
	nt := t.nodeType(n)
	if nt == "test_block" {
		if categoryNode := t.childByField(n, "category"); categoryNode != nil {
			if t.fileCategories == nil {
				t.fileCategories = make(map[string]bool)
			}
			t.fileCategories[t.text(categoryNode)] = true
		}
	}
	if nt == "load_block" {
		if t.fileCategories == nil {
			t.fileCategories = make(map[string]bool)
		}
		t.fileCategories["e2e"] = true
	}
	if nt == "source_file" && t.httpTestHelpersRequested && !t.httpTestHelpersEmitted {
		t.httpTestHelpersEmitted = true
		t.addImport("bytes")
		t.addImport("encoding/json")
		t.addImport("io")
		t.addImport("net/http")
		t.addImport("net/http/httptest")
		t.addImport("strings")
		t.appendPackageDecl(httpTestHelpers)
	}
	if nt == "source_file" && t.wsTestHelpersRequested && !t.wsTestHelpersEmitted {
		t.wsTestHelpersEmitted = true
		t.addImport("fmt")
		t.addImport("net/http/httptest")
		t.addImport("strings")
		t.addImport("time")
		t.addImport("github.com/gorilla/websocket")
		t.appendPackageDecl(wsTestHelpers)
	}
	if nt == "source_file" && t.grpcTestHelpersRequested && !t.grpcTestHelpersEmitted {
		t.grpcTestHelpersEmitted = true
		t.addImport("context")
		t.addImport("fmt")
		t.addImport("net")
		t.addImport("google.golang.org/grpc")
		t.addImport("google.golang.org/grpc/credentials/insecure")
		t.addImport("google.golang.org/grpc/test/bufconn")
		t.appendPackageDecl(grpcTestHelpers)
	}
	if nt == "fuzz_block" {
		t.validateFuzzBlock(n)
	}
	if nt == "signal_name" {
		name := t.text(n)
		if !signalNamePattern.MatchString(name) {
			t.addSemanticError(n, fmt.Sprintf("invalid signal name %q", name), "signal SIGTERM")
		}
	}
	if nt == "factory_declaration" {
		t.collectFactoryDecl(n)
		t.collectedFactoryStarts[n.StartByte()] = true
		return
	}
	if nt == "build_expression" {
		t.pendingBuilds = append(t.pendingBuilds, n)
	}
	if nt == "mock_declaration" {
		t.appendPackageDecl(t.buildMockDecl(n))
		t.collectedMockStarts[n.StartByte()] = true
		return
	}
	if nt == "fake_declaration" {
		t.appendPackageDecl(t.buildFakeDecl(n))
		t.collectedMockStarts[n.StartByte()] = true
		return
	}
	if nt == "spy_declaration" {
		if t.childByField(n, "body") == nil {
			name := "spy"
			if nameNode := t.childByField(n, "name"); nameNode != nil {
				name = t.text(nameNode)
			}
			t.addSemanticError(n,
				fmt.Sprintf("spy %s must declare at least one method", name),
				fmt.Sprintf("spy %s { Publish(topic string) }", name))
			return
		}
		decl := t.buildSpyDecl(n)
		if decl != "" {
			t.appendPackageDecl(decl)
			t.collectedMockStarts[n.StartByte()] = true
		}
		return
	}
	if nt == "fake_clock_directive" && !t.fakeClockTypeCollected {
		// Pre-collect the Clock interface and fakeClock struct for package-level emission.
		t.fakeClockTypeCollected = true
		t.addImport("time")
		t.addImport("sync")
		t.fakeClockTypeDecl = `// Clock interface for time abstraction
type Clock interface {
	Now() time.Time
	Since(t time.Time) time.Duration
	Until(t time.Time) time.Duration
	After(d time.Duration) <-chan time.Time
	NewTicker(d time.Duration) *time.Ticker
}

type fakeClock struct {
	mu      sync.Mutex
	current time.Time
	loc     *time.Location
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loc != nil {
		return c.current.In(c.loc)
	}
	return c.current
}

func (c *fakeClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }
func (c *fakeClock) Until(t time.Time) time.Duration { return t.Sub(c.Now()) }
func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- c.Now().Add(d)
	return ch
}
func (c *fakeClock) NewTicker(d time.Duration) *time.Ticker { return time.NewTicker(d) }

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(d)
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = t
}

func (c *fakeClock) SetLocation(loc *time.Location) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loc = loc
}

		`
		t.appendPackageDecl(t.fakeClockTypeDecl)
		// Don't return — continue recursion to find nested mocks
	}
	if (nt == "eventually_block" || nt == "consistently_block" || nt == "property_block" ||
		(nt == "verify_statement" && t.verifyStatementCallsWithArgs(n)) ||
		(nt == "expect_statement" && t.expectStatementNeedsPollingHelpers(n))) && !t.pollingHelpersEmitted {
		t.pollingHelpersEmitted = true
		t.addImport("fmt")
		t.addImport("reflect")
		t.addImport("sort")
		t.addImport("strings")
		t.appendPackageDecl(pollingAssertionHelpers)
	}
	if nt == "process_block" && !t.syncBufferEmitted {
		t.syncBufferEmitted = true
		t.addImport("sync")
		t.addImport("bytes")
		t.appendPackageDecl(syncBufferHelper)
		// Don't return — continue recursion to find nested mocks
	}
	if nt == "await_statement" && !t.awaitHelpersEmitted {
		t.awaitHelpersEmitted = true
		t.addImport("time")
		t.appendPackageDecl(awaitHelpers)
	}
	for i := 0; i < int(n.ChildCount()); i++ {
		t.collectTopLevel(n.Child(i))
	}
}

// ---------------------------------------------------------------------------
// Main emit dispatcher
// ---------------------------------------------------------------------------

func (t *dmjTranspiler) emit(n *gotreesitter.Node) string {
	switch t.nodeType(n) {
	case "factory_declaration":
		if t.collectedFactoryStarts[n.StartByte()] {
			return ""
		}
		return t.text(n)
	case "test_block":
		return t.emitTestBlock(n)
	case "given_block":
		return t.emitBDDBlock(n, "given")
	case "when_block":
		return t.emitBDDBlock(n, "when")
	case "then_block":
		return t.emitBDDBlock(n, "then")
	case "expect_statement":
		if t.inExecBlock {
			return t.emitExecExpect(n)
		}
		return t.emitExpect(n)
	case "build_expression":
		return t.emitBuildExpression(n)
	case "reject_statement":
		if t.inExecBlock {
			return t.emitExecReject(n)
		}
		return t.emitReject(n)
	case "mock_declaration":
		// Already collected at package level — emit a blank (whitespace preserved
		// by emitDefault's gap logic on the parent).
		if t.collectedMockStarts[n.StartByte()] {
			return ""
		}
		return t.text(n)
	case "lifecycle_hook":
		return t.emitLifecycleHook(n)
	case "verify_statement":
		return t.emitVerify(n)
	case "needs_block":
		return t.emitNeedsBlock(n)
	case "load_block":
		return t.emitLoad(n)
	case "load_config":
		return t.rejectMisplacedNode(n, "load", `load "name" { config { rate: 10 } target { GET "http://localhost" } }`)
	case "target_block":
		return t.rejectMisplacedNode(n, "load", `load "name" { config { rate: 10 } target { GET "http://localhost" } }`)
	case "benchmark_block":
		return t.emitBenchmark(n)
	case "setup_block":
		return t.rejectMisplacedNode(n, "benchmark", `benchmark "name" { setup { ... } measure { ... } }`)
	case "measure_block":
		return t.rejectMisplacedNode(n, "benchmark", `benchmark "name" { setup { ... } measure { ... } }`)
	case "parallel_measure_block":
		return t.rejectMisplacedNode(n, "benchmark", `benchmark "name" { parallel_measure { ... } }`)
	case "report_directive":
		return t.rejectMisplacedNode(n, "benchmark", `benchmark "name" { report_allocs measure { ... } }`)
	case "exec_block":
		return t.emitExec(n)
	case "run_command":
		return t.rejectMisplacedNode(n, "exec", `exec "name" { run "echo hi" }`)
	case "profile_block":
		return t.emitProfile(n)
	case "fake_declaration":
		// Already collected at package level — emit a blank.
		if t.collectedMockStarts[n.StartByte()] {
			return ""
		}
		return t.text(n)
	case "spy_declaration":
		// Already collected at package level — emit a blank.
		if t.collectedMockStarts[n.StartByte()] {
			return ""
		}
		return t.emitSpy(n)
	case "snapshot_block":
		return t.emitSnapshot(n)
	case "eventually_block":
		return t.emitEventually(n)
	case "consistently_block":
		return t.emitConsistently(n)
	case "await_statement":
		return t.emitAwait(n)
	case "property_block":
		return t.emitProperty(n)
	case "fuzz_block":
		return t.emitFuzz(n)
	case "each_do_block":
		return t.emitEachDo(n)
	case "matrix_block":
		return t.emitMatrix(n)
	case "defaults_block":
		return t.rejectMisplacedNode(n, "each ... do or factory", `each "name" { defaults { field: value } { ... } } do { ... }`)
	case "scenario_entry":
		return t.rejectMisplacedNode(n, "each ... do", `each "name" { { field: value } } do { ... }`)
	case "scenario_field":
		return t.rejectMisplacedNode(n, "each ... do, matrix, or factory", `field: value`)
	case "matrix_field":
		return t.rejectMisplacedNode(n, "matrix", `matrix "name" { axis field { value1, value2 } } do { ... }`)
	case "table_declaration":
		return t.emitTable(n)
	case "each_row_block":
		return t.emitEachRow(n)
	case "no_leaks_directive":
		return t.emitNoLeaks(n)
	case "fake_clock_directive":
		return t.emitFakeClock(n)
	case "process_block":
		return t.emitProcess(n)
	case "stop_block":
		return t.emitStop(n)
	case "process_args":
		return t.rejectMisplacedNode(n, "process", `process "name" { run "./server" args { "-port", "8080" } }`)
	case "process_env":
		return t.rejectMisplacedNode(n, "process", `process "name" { run "./server" env { KEY: "value" } }`)
	case "ready_clause":
		return t.rejectMisplacedNode(n, "process", `process "name" { run "./server" ready tcp ":8080" }`)
	case "signal_directive":
		return t.rejectMisplacedNode(n, "stop", `stop server { signal SIGTERM }`)
	case "timeout_directive":
		return t.rejectMisplacedNode(n, "stop", `stop server { timeout 10s }`)
	default:
		return t.emitDefault(n)
	}
}

// emitDefault preserves whitespace by walking children and copying inter-child gaps.
func (t *dmjTranspiler) emitDefault(n *gotreesitter.Node) string {
	cc := int(n.ChildCount())
	if cc == 0 {
		return t.text(n)
	}
	var b strings.Builder
	prev := n.StartByte()
	for i := 0; i < cc; i++ {
		c := n.Child(i)
		if c.StartByte() > prev {
			b.Write(t.src[prev:c.StartByte()])
		}
		b.WriteString(t.emit(c))
		prev = c.EndByte()
	}
	if n.EndByte() > prev {
		b.Write(t.src[prev:n.EndByte()])
	}
	return b.String()
}

// emitTestBody is the same as emitDefault — recurse into block children.
func (t *dmjTranspiler) emitTestBody(n *gotreesitter.Node) string {
	return t.emitDefault(n)
}

// ---------------------------------------------------------------------------
// Test block → func TestXxx(t *testing.T)
// ---------------------------------------------------------------------------

var nonAlphaNum = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func sanitizeTestName(name string) string {
	name = strings.Trim(name, "\"'`")
	parts := nonAlphaNum.Split(name, -1)
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "")
}

func (t *dmjTranspiler) emitTestBlock(n *gotreesitter.Node) string {
	var b strings.Builder

	// Extract name
	nameNode := t.childByField(n, "name")
	name := "Test"
	if nameNode != nil {
		name = sanitizeTestName(t.text(nameNode))
	}

	// Extract tags
	var tags []string
	if tagsNode := t.childByField(n, "tags"); tagsNode != nil {
		for i := 0; i < int(tagsNode.NamedChildCount()); i++ {
			tc := tagsNode.NamedChild(i)
			if t.nodeType(tc) == "tag" {
				tagText := strings.TrimSpace(t.text(tc))
				tags = append(tags, tagText)
				t.validateTag(tc, tagText)
			}
		}
	}

	// Emit any collected mock declarations before the function
	if len(t.mockDecls) > 0 {
		for _, md := range t.mockDecls {
			b.WriteString(md)
		}
		// Clear so we don't re-emit for a second test_block
		t.mockDecls = nil
	}

	// Function signature
	fmt.Fprintf(&b, "func Test%s(%s *testing.T) ", name, t.testVar)

	// Emit body block with inline directives from tags.
	oldParallelizeSubtests := t.parallelizeSubtests
	parallelize := t.shouldParallelizeTest(n, tags)
	t.parallelizeSubtests = parallelize
	defer func() { t.parallelizeSubtests = oldParallelizeSubtests }()
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		if t.nodeType(c) == "block" {
			typeTagLines := t.emitTagDirectives(tags, t.testVar)
			b.WriteString("{\n")
			b.WriteString(t.lineDirective(n))
			if len(typeTagLines) > 0 {
				b.WriteString(typeTagLines)
			}
			if parallelize {
				fmt.Fprintf(&b, "\t%s.Parallel()\n", t.testVar)
			}
			b.WriteString(t.emitBlockInner(c, "\t"))
			b.WriteString("}")
			break
		}
	}
	b.WriteString("\n")

	return b.String()
}

func (t *dmjTranspiler) emitTagDirectives(tags []string, testVar string) string {
	var b strings.Builder
	seen := make(map[string]bool)
	for _, tag := range tags {
		label := strings.TrimSpace(strings.TrimPrefix(tag, "@"))
		if seen[label] {
			continue
		}
		seen[label] = true

		switch label {
		case "skip":
			fmt.Fprintf(&b, "\t%s.Skip(\"skipping @skip\")\n", testVar)
		case "slow":
			t.addImport("testing")
			fmt.Fprintf(&b, "\tif testing.Short() {\n\t\t%s.Skip(\"skipping @slow in short mode\")\n\t}\n", testVar)
		}
	}

	return b.String()
}

func (t *dmjTranspiler) shouldParallelizeTest(n *gotreesitter.Node, tags []string) bool {
	if t.hasTag(tags, "serial") || t.hasTag(tags, "sequential") {
		return false
	}
	if t.containsNodeType(n, "process_block") {
		return false
	}
	// Go forbids combining t.Parallel() with t.Setenv() — detect the pattern in
	// the raw source text of the test block and skip parallelization automatically.
	// os.Setenv is also incompatible; flag it with a comment but still suppress
	// t.Parallel() because the race is just as real.
	blockText := t.text(n)
	if strings.Contains(blockText, "t.Setenv(") || strings.Contains(blockText, "os.Setenv(") {
		return false
	}
	return true
}

// knownTestTags is the safety-default allowlist for `@tag` on a test
// block: exactly the tags that actually change transpiled behavior today
// (emitTagDirectives, shouldParallelizeTest). Accepting arbitrary
// `@identifier` tags (as danmuji used to, and as the README used to claim
// was intentional) means a typo like `@skipp` or an aspirational tag like
// `@focus` compiles clean and silently does nothing — the test author
// believes the tag took effect and it never did.
var knownTestTags = map[string]bool{
	"skip":       true,
	"slow":       true,
	"serial":     true,
	"sequential": true,
	"parallel":   true, // accepted for readability; parallel is the default
}

// validateTag rejects any @tag that isn't in knownTestTags, so a typo or an
// unimplemented tag fails the build instead of compiling clean and quietly
// doing nothing.
func (t *dmjTranspiler) validateTag(tagNode *gotreesitter.Node, tagText string) {
	label := strings.TrimSpace(strings.TrimPrefix(tagText, "@"))
	if knownTestTags[label] {
		return
	}
	known := make([]string, 0, len(knownTestTags))
	for k := range knownTestTags {
		known = append(known, "@"+k)
	}
	sort.Strings(known)
	t.addSemanticError(tagNode,
		fmt.Sprintf("unknown tag %q — danmuji only recognizes: %s", tagText, strings.Join(known, ", ")),
		"remove the tag, or use one of the recognized tags above")
}

func (t *dmjTranspiler) hasTag(tags []string, target string) bool {
	for _, tag := range tags {
		label := strings.TrimSpace(strings.TrimPrefix(tag, "@"))
		if label == target {
			return true
		}
	}
	return false
}

func (t *dmjTranspiler) containsNodeType(n *gotreesitter.Node, target string) bool {
	if n == nil {
		return false
	}
	if t.nodeType(n) == target {
		return true
	}
	for i := 0; i < int(n.ChildCount()); i++ {
		if t.containsNodeType(n.Child(i), target) {
			return true
		}
	}
	return false
}
