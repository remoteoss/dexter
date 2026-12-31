package parser

import (
	"maps"
	"sort"
	"strconv"
	"strings"
)

// parseTextFromTokens is the token-stream replacement for the line-based ParseText.
// It walks a []Token stream from the tokenizer and produces identical Definition
// and Reference output.
func parseTextFromTokens(path string, source []byte, tokens, interp []Token, interpSpans []Span) ([]Definition, []Reference, error) {
	var defs []Definition
	var refs []Reference

	// Keep the import and its filter together through every scope change.
	// A use is a separate kind of injector, resolved through its macro.
	type injector struct {
		ImportOptions
		kind string // reference kind for an unqualified call
	}
	type moduleFrame struct {
		name           string
		depth          int
		savedAliases   map[string]string
		savedInjectors map[string]injector
	}

	var moduleStack []moduleFrame
	// Inline modules and grouped inline function bodies have an expression
	// boundary instead of an end token. Bound every reader to that expression.
	type inlineScope struct {
		outerLimit, moduleCount, outerDepth, outerStart int
		targets                                         PipeTargets
		leftAliases                                     map[string]string
		leftInjectors                                   map[string]injector
	}
	var inlineScopes []inlineScope
	scopeStart := 0
	depth := 0

	aliases := map[string]string{}
	injectors := map[string]injector{}
	// injected are the refs that emitCall added, with the module at
	// their line: a call of a name that the module defines is its own
	// function, and the ref is dropped at the end.
	type injectedRef struct {
		idx    int
		module string
		arity  int // -1 when the call does not show it
	}
	var injected []injectedRef

	n := len(tokens)
	enterInline := func(start, end int, targets PipeTargets) {
		inlineScopes = append(inlineScopes, inlineScope{
			outerLimit: n, moduleCount: len(moduleStack), outerDepth: depth, outerStart: scopeStart, targets: targets,
		})
		scopeStart, n = start, end
		tokens = tokens[:n]
	}

	// A definition inside a quote is code that a macro generates in its
	// caller, not a function of the module that holds the quote, so it is not
	// indexed as one. This is true for every quote in a function body: a
	// macro's, `__using__`'s, and a helper's (`def controller do quote ...`).
	// What `__using__` and its helpers inject is resolved from the source of
	// their bodies (parseUsingBody), and the compiled caller's BEAM records
	// where a generated function was declared. The same rule covers defstruct,
	// defexception, and a defmodule or defimpl in a quote.
	// macroBodies holds the depth inside each open do-block of a function body,
	// innermost last. quoteDepth is the depth inside an open `quote do` block
	// or zero. An inline quote lasts through its complete expression.
	// A body is a macro's when its function is a defmacro or defmacrop other
	// than __using__: a `use` in its quote runs in the caller, while one in a
	// __using__ or helper quote is a link that the use chain follows.
	type functionBody struct {
		depth int
		macro bool
	}
	var macroBodies []functionBody

	// Only blocks that change bindings need a snapshot. Nested blocks
	// and sibling clauses restore the bindings of their own parent.
	type blockScope struct {
		depth     int
		aliases   map[string]string
		injectors map[string]injector
	}
	var scopes []blockScope
	// Walk the entire pipe receiver with the outer bindings, including
	// any nested fn or interpolation. Restore the left operand's bindings
	// before processing explicit arguments.
	pipeBindings := func(inline *inlineScope, offset int) {
		for len(inline.targets) > 0 && offset >= inline.targets[0].End {
			if inline.leftAliases != nil {
				aliases, injectors = inline.leftAliases, inline.leftInjectors
				inline.leftAliases, inline.leftInjectors = nil, nil
			}
			inline.targets = inline.targets[1:]
		}
		if len(inline.targets) > 0 && offset == inline.targets[0].Start && len(scopes) > 0 {
			outer := &scopes[len(scopes)-1]
			if outer.depth == inline.outerDepth+1 {
				inline.leftAliases, inline.leftInjectors = aliases, injectors
				aliases, injectors = outer.aliases, outer.injectors
			}
		}
	}
	restoreScope := func() {
		b := scopes[len(scopes)-1]
		aliases, injectors = b.aliases, b.injectors
		scopes = scopes[:len(scopes)-1]
	}
	quoteDepth, quoteLine, quoteEnd, quoteStart := 0, 0, 0, 0
	quoteBodyFrom, quoteBodyLimit, quoteEndByte := 0, 0, 0
	quoteAllowUnquote := false
	// quoteInMacro is whether the open quote is in a macro's body.
	quoteInMacro := false
	// An inline body can start with a quote on a separate line from its head.
	inlineBodyStart, inlineMacro := -1, false
	inQuote := func(line int) bool {
		return (quoteDepth > 0 && depth >= quoteDepth) || (quoteEnd != 0 && line >= quoteLine)
	}
	// quoteInjectors holds the injectors and their filters
	// before the open quote block: an import or use in a quote is code for
	// the caller, so it applies to the quote only and ends with it.
	var quoteAliases map[string]string
	var quoteInjectors map[string]injector
	// Both the ordinary walk and the line reader (declaration heads and
	// module attributes) must recognize a quote before entering its body.
	markQuote := func(at int) {
		if quoteDepth != 0 || quoteEnd != 0 || TokenText(source, tokens[at]) != "quote" || FollowsDot(tokens, at) {
			return
		}
		do := ScanQuoteHead(source, tokens, at+1)
		if do < 0 {
			return
		}
		bodyStart, bodyEnd, allow := ScanQuoteBodyWithOptions(source, tokens, at+1)
		if bodyStart >= bodyEnd {
			return
		}
		// At module level a stored quote does not inject into the provider.
		quoteInMacro = true
		if at == inlineBodyStart {
			quoteInMacro = inlineMacro
		} else if len(macroBodies) > 0 {
			quoteInMacro = macroBodies[len(macroBodies)-1].macro
		}
		quoteBodyFrom, quoteBodyLimit = bodyStart, bodyEnd
		quoteStart, quoteEndByte = tokens[bodyStart].Start, tokens[bodyEnd-1].End
		quoteAllowUnquote = allow
		if tokens[do].Kind == TokDo {
			// The do is counted when the walk reaches it.
			quoteDepth = depth + 1
		} else {
			quoteLine, quoteEnd = tokens[do].Line, bodyEnd
		}
	}
	leaveQuote := func() {
		quoteDepth, quoteEnd, quoteStart = 0, 0, 0
		quoteBodyFrom, quoteBodyLimit, quoteEndByte = 0, 0, 0
		quoteAllowUnquote = false
		if quoteAliases != nil {
			aliases, quoteAliases = quoteAliases, nil
		}
		if quoteInjectors != nil {
			injectors = quoteInjectors
			quoteInjectors = nil
		}
	}
	leaveBlocks := func() {
		if quoteDepth > depth {
			leaveQuote()
		}
		for len(scopes) > 0 && scopes[len(scopes)-1].depth > depth {
			restoreScope()
		}
		for len(macroBodies) > 0 && macroBodies[len(macroBodies)-1].depth > depth {
			macroBodies = macroBodies[:len(macroBodies)-1]
		}
	}
	// Snapshot only on the first write. A change in a quote belongs to
	// that quote: saving it as the function's original scope would bring
	// back quoted imports when the function closes.
	saveBodyScope := func(kind TokenKind) {
		if quoteDepth != 0 || quoteEnd != 0 {
			if kind == TokAlias || kind == TokRequire {
				if quoteAliases == nil {
					quoteAliases = copyMap(aliases)
				}
			} else if quoteInjectors == nil {
				quoteInjectors = maps.Clone(injectors)
			}
			return
		}
		if depth == 0 || len(moduleStack) > 0 && moduleStack[len(moduleStack)-1].depth == depth {
			return
		}
		if len(scopes) == 0 || scopes[len(scopes)-1].depth != depth {
			scopes = append(scopes, blockScope{depth: depth, aliases: aliases, injectors: injectors})
			aliases, injectors = copyMap(aliases), maps.Clone(injectors)
		}
	}

	tokenText := func(t Token) string {
		return TokenText(source, t)
	}

	nextSig := func(from int) int {
		return NextSigToken(tokens, n, from)
	}

	collectModuleName := func(i int) (string, int) {
		return CollectModuleName(source, tokens, n, i)
	}

	collectParamsFromTokens := func(i int) (int, int, []string, int) {
		return CollectParams(source, tokens, n, i)
	}

	fixParamNames := func(names []string) []string {
		return FixParamNames(names)
	}

	currentModule := func() string {
		if len(moduleStack) > 0 {
			return moduleStack[len(moduleStack)-1].name
		}
		return ""
	}
	// selfModuleAt is the module that `__MODULE__` names at offset: the
	// current module, or none in a quote outside unquote(...), where it is
	// the module that calls the macro.
	selfModuleAt := func(_ int, offset int) string {
		if quoteBodyLimit > 0 && offset >= quoteStart && offset < quoteEndByte {
			if !quoteAllowUnquote || !InsideUnquoteRange(source, tokens[:n], interpSpans, quoteBodyFrom, quoteBodyLimit, offset) {
				return ""
			}
		}
		return currentModule()
	}

	// processModuleDef handles defmodule/defprotocol/defimpl.
	// It collects the module name, scans forward to consume the TokDo token,
	// increments depth, and pushes the module frame with the post-increment depth.
	// An inline module closes at its expression boundary.
	processModuleDef := func(i int, kind string) int {
		kwLine := tokens[i-1].Line
		quoted := inQuote(kwLine)
		j := nextSig(i)
		name, j := collectModuleName(j)
		if name == "" {
			return i
		}
		if kind == "defimpl" {
			// The protocol name is resolved like any module reference; it is
			// not nested (`defimpl Inspect, for: __MODULE__` inside MyApp.User
			// implements Inspect).
			if resolved := ResolveModuleRef(name, aliases, currentModule()); resolved != "" {
				name = resolved
			}
		} else {
			var short, full string
			name, short, full = NestedModuleName(name, currentModule())
			// A nested module is an alias in the module around it, from here
			// to its end, as if it had `alias Outer.Short`. The frame pushed
			// below saves the aliases with it, so it lasts after this module
			// ends.
			if short != "" && !quoted {
				aliases[short] = full
			}
		}

		// Always emit the module definition — even `, do:` one-liners must be
		// tracked so callers can find the module. A module in a quote is
		// defined where the macro expands, not here; its frame is still pushed
		// so that its do-block is counted.
		if !quoted {
			defs = append(defs, Definition{
				Module:   name,
				Line:     kwLine,
				FilePath: path,
				Kind:     kind,
			})
		}

		headEnd := ScanModuleHeadEnd(source, tokens, j)
		if kind == "defimpl" {
			// `defimpl Proto, for: Mod` (or `for: [A, B]`) references each
			// module it implements the protocol for; the walk below skips
			// these tokens.
			for k := j; k+1 < headEnd; k++ {
				if tokens[k].Kind != TokIdent || tokenText(tokens[k]) != "for" || tokens[k+1].Kind != TokColon {
					continue
				}
				m := nextSig(k + 2)
				inList := m < n && tokens[m].Kind == TokOpenBracket
				if inList {
					m = nextSig(m + 1)
				}
				for m < headEnd {
					mod, next := collectModuleName(m)
					if mod == "" {
						break
					}
					if resolved := ResolveModuleRef(mod, aliases, currentModule()); resolved != "" {
						refs = append(refs, Reference{Module: resolved, Line: tokens[m].Line, FilePath: path, Kind: "impl"})
					}
					if !inList {
						break
					}
					m = nextSig(next)
					if m < n && tokens[m].Kind == TokComma {
						m = nextSig(m + 1)
						continue
					}
					break
				}
				break
			}
		}
		body := headEnd + 1
		frameDepth := depth + 1
		if headEnd >= n || tokens[headEnd].Kind != TokDo {
			start, end := ScanDeclarationBody(source, tokens, headEnd)
			if start >= end {
				return end
			}
			enterInline(start, end, nil)
			frameDepth = -1 // closed at the expression boundary
			body = start
		}
		depth++
		moduleStack = append(moduleStack, moduleFrame{
			name: name, depth: frameDepth, savedAliases: copyMap(aliases),
			savedInjectors: maps.Clone(injectors),
		})
		return body
	}

	// Module references inside a typespec name types, not functions:
	// `@spec put_meta(Ecto.Schema.schema(), meta)` refers to the type
	// Ecto.Schema.schema, not to the macro of that name. They are recorded
	// under their own kind so a lookup for a function can leave them out and a
	// lookup for a type can pick them out. The token range uses the same
	// statement-boundary scanner as open-document lookup.
	typespecStart, typespecEnd := -1, -1
	callKind := func(pos int) string {
		if pos >= typespecStart && pos < typespecEnd {
			return "typespec"
		}
		return "call"
	}

	// Bare names can be calls or variables. Use the same test on declaration
	// lines, in blocks and in the editor. An interpolation's reduced token
	// stream omits punctuation, so read its arity from the original span.
	interpCalls := InterpArities{Source: source, Spans: interpSpans}
	emitCall := func(name string, pos int, inInterp bool) {
		if elixirKeyword[name] {
			return
		}
		const argsUnread = -2
		cm := currentModule()
		arity, line := argsUnread, 0
		var kind string
		for mod, filter := range injectors {
			if arity == argsUnread && filter.Kind == "only" && !filter.Allows(name, -1) {
				continue
			}
			if arity == argsUnread {
				if inInterp {
					arity = interpCalls.Arity(interp[pos])
					if arity < 0 {
						return // a variable, not a call
					}
					line, kind = interp[pos].Line, "call"
				} else {
					var call bool
					arity, call = BareCall(source, tokens[:n], pos, true)
					if !call {
						return
					}
					line, kind = tokens[pos].Line, callKind(pos)
				}
			}
			if !filter.Allows(name, arity) {
				continue
			}
			refKind := kind
			if kind == "call" {
				refKind = filter.kind
			}
			injected = append(injected, injectedRef{len(refs), cm, arity})
			refs = append(refs, Reference{Module: mod, Function: name, Arity: arity, Line: line, FilePath: path, Kind: refKind})
		}
	}

	emitModuleRef := func(modName string, line int, kind string) {
		resolved := resolveModule(modName, currentModule())
		if !strings.Contains(resolved, "__MODULE__") {
			refs = append(refs, Reference{Module: resolved, Line: line, FilePath: path, Kind: kind})
		}
	}

	scanDelegateOpts := func(i int) (string, string) {
		var delegateTo, delegateAs string
		bracketDepth := 0
		for i < n {
			tok := tokens[i]
			if tok.Kind == TokEOF {
				break
			}
			if bracketDepth == 0 {
				switch tok.Kind {
				case TokEnd, TokDef, TokDefp, TokDefmacro, TokDefmacrop,
					TokDefguard, TokDefguardp, TokDefdelegate, TokDefmodule,
					TokDefprotocol, TokDefimpl, TokAlias, TokImport:
					return delegateTo, delegateAs
				}
			}
			switch tok.Kind {
			case TokOpenParen, TokOpenBracket, TokOpenBrace:
				bracketDepth++
			case TokCloseParen, TokCloseBracket, TokCloseBrace:
				bracketDepth--
			}
			if tok.Kind == TokIdent {
				text := tokenText(tok)
				if text == "to" && i+1 < n && tokens[i+1].Kind == TokColon {
					j := nextSig(i + 2)
					modName, _ := collectModuleName(j)
					if modName != "" {
						target := modName
						if currentModule() != "" {
							target = strings.ReplaceAll(target, "__MODULE__", currentModule())
						}
						if resolved, ok := aliases[target]; ok {
							delegateTo = resolved
						} else if parts := strings.SplitN(target, ".", 2); len(parts) == 2 {
							if resolved, ok := aliases[parts[0]]; ok {
								delegateTo = resolved + "." + parts[1]
							} else {
								delegateTo = target
							}
						} else {
							delegateTo = target
						}
					}
				}
				if text == "as" && i+1 < n && tokens[i+1].Kind == TokColon {
					j := nextSig(i + 2)
					if j < n {
						switch tokens[j].Kind {
						case TokAtom:
							atomText := tokenText(tokens[j])
							if len(atomText) > 1 && atomText[0] == ':' {
								delegateAs = atomText[1:]
							}
						case TokIdent:
							delegateAs = tokenText(tokens[j])
						}
					}
				}
			}
			i++
		}
		return delegateTo, delegateAs
	}

	// extractModuleRefs emits call/struct refs for module references in a token range.
	// Only processes TokModule tokens that start with ASCII uppercase (matching old regex behavior).
	extractModuleRefs := func(lineStart, lineEnd int) {
		refs = collectModuleRefs(source, path, tokens, lineStart, lineEnd, aliases, currentModule(), selfModuleAt, callKind, nil, refs)
	}

	// flushInterpRefs emits the refs written inside a #{} interpolation. The
	// tokenizer keeps those tokens in their own stream (see TokenResult.Interp),
	// so they are drained here in byte order as the walker passes them, which
	// is what gives them the aliases and the enclosing module in force at that
	// point in the file.
	interpPos := 0
	flushInterpRefs := func(upTo int) {
		start := interpPos
		for interpPos < len(interp) && interp[interpPos].Start < upTo {
			interpPos++
		}
		if interpPos > start {
			if len(injectors) > 0 {
				w := NewTokenWalker(source, interp[:interpPos])
				w.SetPos(start)
				for w.NextIdentifier("") {
					if !FollowsDotAt(source, interp, w.Pos()) {
						emitCall(w.CurrentText(), w.Pos(), true)
					}
					w.Advance()
				}
			}
			refs = collectModuleRefs(source, path, interp, start, interpPos, aliases, currentModule(), selfModuleAt, callRefKind, interpSpans, refs)
		}
	}

	// trackLineDepth scans tokens[lineStart:lineEnd] for TokDo/TokFn/TokEnd
	// and updates depth accordingly. TokEnd also checks for module stack pops.
	trackLineDepth := func(lineStart, lineEnd, from int) {
		for j := lineStart; j < lineEnd; j++ {
			switch tokens[j].Kind {
			case TokIdent:
				if j >= from && tokens[j].End-tokens[j].Start == 5 {
					markQuote(j)
				}
			case TokDo, TokFn:
				TrackBlockDepth(tokens[j].Kind, &depth)
			case TokEnd:
				prevDepth := depth
				TrackBlockDepth(tokens[j].Kind, &depth)
				if len(moduleStack) > 0 && moduleStack[len(moduleStack)-1].depth == prevDepth {
					frame := moduleStack[len(moduleStack)-1]
					moduleStack = moduleStack[:len(moduleStack)-1]
					aliases = frame.savedAliases
					injectors = frame.savedInjectors
				}
				leaveBlocks()
			}
		}
	}

	// Main token walker
	i := 0
	for i < n || len(inlineScopes) > 0 {
		if quoteEnd != 0 && i >= quoteEnd {
			// A literal can be the last token of an inline quote. Resolve
			// its interpolations while __MODULE__ still names the caller.
			if interpPos < len(interp) {
				flushInterpRefs(tokens[quoteEnd-1].End)
			}
			leaveQuote()
		}
		if i >= n {
			scope := inlineScopes[len(inlineScopes)-1]
			inlineScopes = inlineScopes[:len(inlineScopes)-1]
			i = n
			tokens = tokens[:scope.outerLimit]
			if interpPos < len(interp) && i > 0 {
				flushInterpRefs(tokens[i-1].End)
			}
			depth = scope.outerDepth
			leaveBlocks()
			if len(moduleStack) > scope.moduleCount {
				frame := moduleStack[scope.moduleCount]
				aliases, injectors = frame.savedAliases, frame.savedInjectors
				moduleStack = moduleStack[:scope.moduleCount]
			}
			n, scopeStart = scope.outerLimit, scope.outerStart
			continue
		}
		tok := tokens[i]

		if interpPos < len(interp) {
			flushInterpRefs(tok.Start)
		}
		if len(inlineScopes) > 0 {
			pipeBindings(&inlineScopes[len(inlineScopes)-1], tok.Start)
		}

		if len(scopes) > 0 && scopes[len(scopes)-1].depth == depth && StartsSiblingBranch(source, tokens, i) {
			restoreScope()
		}
		switch tok.Kind {
		case TokEOL, TokComment, TokString, TokHeredoc, TokSigil,
			TokCharLiteral, TokAtom, TokNumber, TokOther,
			TokDot, TokColon, TokCloseParen,
			TokOpenBracket, TokCloseBracket, TokOpenBrace, TokCloseBrace,
			TokOpenAngle, TokCloseAngle, TokBackslash, TokRightArrow,
			TokLeftArrow, TokAssoc, TokDoubleColon, TokComma, TokWhen:
			i++
			continue

		case TokOpenParen:
			// Declarations and inline modules already bounded their own
			// expression. Nested keyword bodies (if x, do: (...)) need
			// the same restoration on leaving the group.
			if i != inlineBodyStart && i != scopeStart {
				if end, targets := ScanInlineBindings(source, tokens, i); end != 0 {
					enterInline(i, end, targets)
					depth++
				}
			}
			i++
			continue

		case TokEOF:
			i = n
			continue

		case TokEnd:
			prevDepth := depth
			TrackBlockDepth(tok.Kind, &depth)
			if len(moduleStack) > 0 && moduleStack[len(moduleStack)-1].depth == prevDepth {
				frame := moduleStack[len(moduleStack)-1]
				moduleStack = moduleStack[:len(moduleStack)-1]
				aliases = frame.savedAliases
				injectors = frame.savedInjectors
			}
			leaveBlocks()
			i++
			continue

		case TokDo, TokFn:
			TrackBlockDepth(tok.Kind, &depth)
			i++
			continue

		case TokDefmodule:
			i++
			i = processModuleDef(i, "module")
			continue

		case TokDefprotocol:
			i++
			i = processModuleDef(i, "defprotocol")
			continue

		case TokDefimpl:
			i++
			i = processModuleDef(i, "defimpl")
			continue

		case TokDef, TokDefp, TokDefmacro, TokDefmacrop, TokDefguard, TokDefguardp, TokDefdelegate:
			cm := currentModule()
			if cm == "" {
				i++
				continue
			}
			kind := tokenText(tok)
			defLine := tok.Line
			declarationIdx := i
			funcName, j, ok := StaticDeclarationName(source, tokens, n, declarationIdx)
			if !ok {
				i = j
				goto extractRefsForLine
			}
			{
				j++

				maxArity, defaultCount, paramNames, headFrom := CollectDeclarationParams(source, tokens, n, j)
				paramNames = fixParamNames(paramNames)

				var delegateTo, delegateAs string
				if kind == "defdelegate" {
					delegateTo, delegateAs = scanDelegateOpts(headFrom)
				}

				if kind == "def" || kind == "defp" || kind == "defmacro" || kind == "defmacrop" {
					macro := (kind == "defmacro" || kind == "defmacrop") && funcName != "__using__"
					headEnd := ScanFunctionHeadEnd(source, tokens, headFrom)
					if headEnd < n && tokens[headEnd].Kind == TokDo {
						// The do still has to be counted by the main walk.
						macroBodies = append(macroBodies, functionBody{depth: depth + 1, macro: macro})
					} else {
						inlineBodyStart, inlineMacro = InlineDeclarationBodyStart(source, tokens, headEnd), macro
						if end, targets := ScanInlineBindings(source, tokens, inlineBodyStart); end > 0 {
							enterInline(declarationIdx, end, targets)
							depth++
							macroBodies = append(macroBodies, functionBody{depth: depth, macro: macro})
						}
					}
				}
				if inQuote(defLine) {
					i = j
					goto extractRefsForLine
				}

				minArity := maxArity - defaultCount
				for arity := minArity; arity <= maxArity; arity++ {
					params := JoinParams(paramNames, arity)
					defs = append(defs, Definition{
						Module:     cm,
						Function:   funcName,
						Arity:      arity,
						Line:       defLine,
						FilePath:   path,
						Kind:       kind,
						DelegateTo: delegateTo,
						DelegateAs: delegateAs,
						Params:     params,
					})
				}
				i = j
			}
			goto extractRefsForLine

		case TokDefstruct:
			cm := currentModule()
			if cm != "" && !inQuote(tok.Line) {
				defs = appendStructDefs(defs, cm, path, tok.Line, "defstruct")
			}
			i++
			goto extractRefsForLine

		case TokDefexception:
			cm := currentModule()
			// The exception's struct; `__exception__` is a key of it, not a
			// function.
			if cm != "" && !inQuote(tok.Line) {
				defs = appendStructDefs(defs, cm, path, tok.Line, "defexception")
			}
			i++
			goto extractRefsForLine

		case TokAlias:
			saveBodyScope(tok.Kind)
			aliasLine := tok.Line
			i++
			j := DirectiveArgStart(tokens, n, i-1)
			modName, k := collectModuleName(j)
			if modName == "" {
				i = k
				continue
			}
			cm := currentModule()

			// The module name on an alias line is itself resolved through the
			// aliases already in scope: `alias A.B` then `alias B.C`.
			modName = ExpandAliasPrefix(modName, aliases)

			// Multi-alias: alias MyApp.{Users, Accounts}
			if children, nextPos, ok := ScanMultiAliasChildren(source, tokens, n, k, false); ok {
				parentResolved := resolveModule(modName, cm)
				for _, childName := range children {
					fullChild := parentResolved + "." + childName
					aliases[AliasShortName(childName)] = fullChild
					emitModuleRef(fullChild, aliasLine, "alias")
				}
				i = nextPos
				continue
			}

			// Alias with as:
			if asName, nextPos, ok := ScanKeywordOptionValue(source, tokens, n, k, "as"); ok {
				resolved := resolveModule(modName, cm)
				if !strings.Contains(resolved, "__MODULE__") {
					aliases[asName] = resolved
					refs = append(refs, Reference{Module: resolved, Line: aliasLine, FilePath: path, Kind: "alias"})
				}
				i = nextPos
				continue
			}

			// Simple alias
			{
				resolved := resolveModule(modName, cm)
				aliases[AliasShortName(resolved)] = resolved
				emitModuleRef(resolved, aliasLine, "alias")
			}
			i = k
			continue

		case TokImport:
			saveBodyScope(tok.Kind)
			importLine := tok.Line
			i++
			j := DirectiveArgStart(tokens, n, i-1)
			modName, k := collectModuleName(j)
			if modName != "" {
				resolved := ResolveModuleRef(modName, aliases, currentModule())
				if resolved != "" {
					refs = append(refs, Reference{Module: resolved, Line: importLine, FilePath: path, Kind: "import"})

					// `import Mod, only: [fun: 1]` names Mod.fun, on the line
					// of the key, and brings in only the names of the list;
					// except: brings in the others.
					opts := ScanImportOptions(source, tokens, n, k)
					effective := opts
					if opts.Kind == "except" {
						effective = opts.After(injectors[resolved].ImportOptions)
					}
					injectors[resolved] = injector{ImportOptions: effective, kind: effective.ReferenceKind()}
					if opts.Kind == "only" {
						for _, key := range opts.Keys {
							refs = append(refs, Reference{Module: resolved, Function: key.Name, Arity: key.Arity, Line: key.Line, FilePath: path, Kind: "import_only"})
						}
					}
				}
			}
			i = k
			continue

		case TokUse:
			useLine := tok.Line
			i++
			j := DirectiveArgStart(tokens, n, i-1)
			modName, k := collectModuleName(j)
			if modName != "" {
				resolved := ResolveModuleRef(modName, aliases, currentModule())
				if resolved != "" {
					if inQuote(useLine) && quoteInMacro {
						// A `use` in the quote of a macro (not __using__)
						// runs in the module that calls the macro: it names
						// the module, but this module does not use it.
						refs = append(refs, Reference{Module: resolved, Line: useLine, FilePath: path, Kind: "quoted_use"})
					} else {
						saveBodyScope(tok.Kind)
						refs = append(refs, Reference{Module: resolved, Line: useLine, FilePath: path, Kind: "use"})
						injectors[resolved] = injector{kind: RefCallUsing}
					}
				}
			}
			i = k
			continue

		case TokRequire:
			requireLine := tok.Line
			i++
			j := DirectiveArgStart(tokens, n, i-1)
			modName, k := collectModuleName(j)
			if modName == "" {
				i = k
				goto extractRefsForLine
			}
			cm := currentModule()

			// Check for require Module, as: Name
			if asName, nextPos, ok := ScanKeywordOptionValue(source, tokens, n, k, "as"); ok {
				resolved := ResolveModuleRef(modName, aliases, cm)
				if resolved != "" {
					saveBodyScope(tok.Kind)
					aliases[asName] = resolved
					refs = append(refs, Reference{Module: resolved, Line: requireLine, FilePath: path, Kind: "require"})
				}
				i = nextPos
				continue
			}

			// Simple require (no as:) — still emit reference but no alias
			resolved := ResolveModuleRef(modName, aliases, cm)
			if resolved != "" {
				refs = append(refs, Reference{Module: resolved, Line: requireLine, FilePath: path, Kind: "require"})
			}
			i = k
			continue

		case TokAttrType:
			declarationIdx := i
			typespecStart = i
			typespecEnd = ScanTypespecEnd(source, tokens, n, i)
			cm := currentModule()
			if cm != "" {
				attrLine := tok.Line
				attrText := tokenText(tok)
				kind := "type"
				switch attrText {
				case "@opaque":
					kind = "opaque"
				case "@typep":
					i++
					goto extractRefsForLine
				}
				name, j, ok := StaticDeclarationName(source, tokens, n, declarationIdx)
				if ok {
					arity := 0
					pj := nextSig(j + 1)
					if pj < n && tokens[pj].Kind == TokOpenParen {
						arity, _, _, _ = collectParamsFromTokens(pj)
					}
					defs = append(defs, Definition{
						Module:   cm,
						Function: name,
						Arity:    arity,
						Line:     attrLine,
						FilePath: path,
						Kind:     kind,
					})
				}
				i = j
			} else {
				i++
			}
			goto extractRefsForLine

		case TokAttrBehaviour:
			cm := currentModule()
			if cm != "" {
				attrLine := tok.Line
				i++
				j := nextSig(i)
				modName, k := collectModuleName(j)
				if modName != "" {
					// `alias Ecto.Changeset.Relation` then `@behaviour Relation`.
					resolved := resolveModule(ExpandAliasPrefix(modName, aliases), cm)
					if !strings.Contains(resolved, "__MODULE__") {
						refs = append(refs, Reference{Module: resolved, Line: attrLine, FilePath: path, Kind: "behaviour"})
					}
				}
				i = k
			} else {
				i++
			}
			goto extractRefsForLine

		case TokAttrCallback:
			declarationIdx := i
			typespecStart = i
			typespecEnd = ScanTypespecEnd(source, tokens, n, i)
			cm := currentModule()
			if cm != "" {
				attrLine := tok.Line
				attrText := tokenText(tok)
				kind := "callback"
				if attrText == "@macrocallback" {
					kind = "macrocallback"
				}
				name, j, ok := StaticDeclarationName(source, tokens, n, declarationIdx)
				if ok {
					arity := 0
					pj := nextSig(j + 1)
					if pj < n && tokens[pj].Kind == TokOpenParen {
						arity, _, _, _ = collectParamsFromTokens(pj)
					}
					defs = append(defs, Definition{
						Module:   cm,
						Function: name,
						Arity:    arity,
						Line:     attrLine,
						FilePath: path,
						Kind:     kind,
					})
				}
				i = j
			} else {
				i++
			}
			goto extractRefsForLine

		case TokAttrSpec:
			typespecStart = i
			typespecEnd = ScanTypespecEnd(source, tokens, n, i)
			i++
			goto extractRefsForLine

		case TokAttrDoc, TokAttr:
			// @derive Protocol, {Protocol, opts}, or a list of them: each is an
			// implementation of the protocol for this module, which the
			// protocol's __deriving__ (or its Any implementation) generates.
			// The row is a reference to the protocol, with the deriving module
			// in its function column. In a quote, it derives for the caller.
			if tok.Kind == TokAttr && tok.End-tok.Start == 7 && string(source[tok.Start:tok.End]) == "@derive" {
				if cm := currentModule(); cm != "" && !inQuote(tok.Line) {
					for _, p := range DeriveProtocols(source, tokens, n, i+1) {
						resolved := ResolveModuleRef(p, aliases, cm)
						if resolved != "" && !strings.Contains(resolved, "__MODULE__") {
							refs = append(refs, Reference{Module: resolved, Function: cm, Arity: -1, Line: tok.Line, FilePath: path, Kind: "derive"})
						}
					}
				}
			}
			// An attribute read inside an expression (`f(@handler, from(x))`)
			// is a value: the walk goes on, and finds the calls after it.
			if tok.Kind == TokAttr && i > 0 && tokens[i-1].Kind != TokEOL && tokens[i-1].Kind != TokComment {
				i++
				continue
			}
			i++
			goto extractRefsForLine

		case TokPercent:
			// %Module{ struct literal
			if i+1 < n && tokens[i+1].Kind == TokModule && isUserModule(source, tokens[i+1]) {
				modName, k := collectModuleName(i + 1)
				if k < n && tokens[k].Kind == TokOpenBrace {
					cm := currentModule()
					resolved := ResolveModuleRef(modName, aliases, cm)
					if resolved != "" {
						refs = append(refs, Reference{Module: resolved, Line: tok.Line, FilePath: path, Kind: callKind(i)})
					}
					i = k + 1
					continue
				}
			}
			i++
			continue

		case TokModule:
			// A suffix after a dot was already read with its receiver
			// (possibly on a def line), or belongs to a dynamic receiver.
			if FollowsDot(tokens, i) {
				i++
				continue
			}
			// `__MODULE__.fun()` and `__MODULE__.Sub.fun()` call a function of
			// the module (or of a nested one), which the walk knows.
			if tokenText(tok) == "__MODULE__" {
				if ref, k, ok := selfModuleCall(source, tokens, n, i, selfModuleAt(tok.Line, tok.Start)); ok {
					ref.FilePath, ref.Kind = path, callKind(i)
					refs = appendCallRefs(refs, tok.Line, ref)
					i = k
				} else {
					// `__MODULE__.Sub` names cm.Sub, not a module Sub.
					_, i = collectModuleName(i)
				}
				continue
			}
			// Skip __MODULE__ and other non-ASCII-uppercase module tokens
			if !isUserModule(source, tok) {
				i++
				continue
			}

			cm := currentModule()
			modName, k := collectModuleName(i)

			// Skip if preceded by % (struct literal handled by TokPercent case)
			if i > 0 && tokens[i-1].Kind == TokPercent {
				i = k
				continue
			}

			// Module.function call
			if fn := remoteFunctionToken(source, tokens, n, k); fn >= 0 {
				funcName := tokenText(tokens[fn])
				if !elixirKeyword[funcName] {
					resolved := ResolveModuleRef(modName, aliases, cm)
					if resolved != "" {
						refs = appendCallRefs(refs, tok.Line, Reference{Module: resolved, Function: funcName, Arity: callArity(source, tokens, n, fn), Line: tokens[fn].Line, FilePath: path, Kind: callKind(i)})
					}
				}
				i = fn + 1
				continue
			}

			// Standalone module ref (skip self-references)
			if modName != cm {
				resolved := ResolveModuleRef(modName, aliases, cm)
				if resolved != "" {
					refs = append(refs, Reference{Module: resolved, Line: tok.Line, FilePath: path, Kind: callKind(i)})
				}
			}
			i = k
			continue

		case TokIdent:
			if tok.End-tok.Start == 5 && !FollowsDot(tokens, i) {
				markQuote(i)
			}
			if len(injectors) > 0 {
				emitCall(tokenText(tok), i, false)
			}
			i++
			continue
		}

		i++
		continue

	extractRefsForLine:
		{
			triggerLine := tok.Line
			lineStart := i
			for lineStart > scopeStart && tokens[lineStart-1].Line == triggerLine && tokens[lineStart-1].Kind != TokEOL && !isSemicolon(source, tokens[lineStart-1]) {
				lineStart--
			}
			lineEnd := i
			for lineEnd < n && tokens[lineEnd].Kind != TokEOL && tokens[lineEnd].Kind != TokEOF && !isSemicolon(source, tokens[lineEnd]) {
				// A nested branch can open on the declaration line. The
				// main walk must see its opener before any directives.
				if tokens[lineEnd].Kind == TokOpenParen && lineEnd > i && inlineBindingStart(source, tokens, lineEnd) {
					break
				}
				lineEnd++
			}

			if lineStart == lineEnd {
				// A partially typed declaration can end exactly at its scope boundary.
				i = lineEnd
				continue
			}
			// Track depth changes (TokDo/TokFn/TokEnd) on this line so that
			// def/defp/case/fn blocks that open here are properly counted.
			trackLineDepth(lineStart, lineEnd, i)

			extractModuleRefs(lineStart, lineEnd)

			// The outer walk skips these tokens. Declarations, module
			// attributes and defstruct defaults can all hold bare calls;
			// typespecs and behaviour attributes name types or modules.
			if len(injectors) > 0 {
				switch tokens[lineStart].Kind {
				case TokAttrType, TokAttrSpec, TokAttrCallback, TokAttrBehaviour:
				default:
					w := NewTokenWalker(source, tokens[:lineEnd])
					w.SetPos(lineStart + 1)
					for w.NextIdentifier("") {
						emitCall(w.CurrentText(), w.Pos(), false)
						w.Advance()
					}
				}
			}

			// Advance past this line
			i = lineEnd
		}
	}

	if interpPos < len(interp) {
		flushInterpRefs(len(source) + 1)
	}

	if len(injected) > 0 {
		type nameArity struct {
			name  string
			arity int
		}
		defined := map[string]map[nameArity]bool{}
		for _, d := range defs {
			if !IsFunctionKind(d.Kind) {
				// A @callback or @type of the name is not a function that
				// a call can reach.
				continue
			}
			if defined[d.Module] == nil {
				defined[d.Module] = map[nameArity]bool{}
			}
			defined[d.Module][nameArity{d.Function, d.Arity}] = true
		}
		// A call whose arity the module defines is the module's own
		// function. A call whose arity is not known stays.
		drop := map[int]bool{}
		for _, r := range injected {
			if r.arity >= 0 && defined[r.module][nameArity{refs[r.idx].Function, r.arity}] {
				drop[r.idx] = true
			}
		}
		if len(drop) > 0 {
			kept := refs[:0]
			for i, r := range refs {
				if !drop[i] {
					kept = append(kept, r)
				}
			}
			refs = kept
		}
	}
	return defs, dedupeRefs(refs), nil
}

// A split call has two edit sites. Module rename needs the receiver line,
// while function rename and call hierarchy need the function line.
func appendCallRefs(refs []Reference, moduleLine int, call Reference) []Reference {
	if moduleLine != call.Line {
		refs = append(refs, Reference{Module: call.Module, Line: moduleLine, FilePath: call.FilePath, Kind: call.Kind})
	}
	return append(refs, call)
}

// callRefKind is the kind every interpolated reference carries: a typespec
// holds no string, so the typespec/call distinction cannot arise there.
func callRefKind(int) string { return "call" }

// collectModuleRefs walks toks[from:to) and appends a reference for every
// module name it finds: `Mod.fun(...)` as a call, `%Mod{}` and a bare `Mod` as
// a module reference. It serves both token streams — the file's own tokens and
// the interpolation tokens the tokenizer keeps beside them — so the two cannot
// drift apart. kindAt gives the reference kind for a token index, which is how
// a typespec reference is told apart from a call.
// interpSpans is set for the #{} stream, which holds no brackets: a call's
// arity there is read from its interpolation (see InterpCallArity).
func collectModuleRefs(source []byte, path string, toks []Token, from, to int, aliases map[string]string, cm string, selfModuleAt func(int, int) string, kindAt func(int) string, interpSpans []Span, refs []Reference) []Reference {
	tn := len(toks)
	interpArities := InterpArities{Source: source, Spans: interpSpans}
	arityAt := func(pos int) int {
		if interpSpans != nil {
			return interpArities.Arity(toks[pos])
		}
		return callArity(source, toks, tn, pos)
	}
	for j := from; j < to; j++ {
		tok := toks[j]
		if tok.Kind == TokModule && FollowsDotAt(source, toks, j) {
			continue
		}

		// %Module{ struct literal
		if tok.Kind == TokPercent && j+1 < to && toks[j+1].Kind == TokModule && isUserModule(source, toks[j+1]) {
			modName, k := CollectModuleName(source, toks, tn, j+1)
			if k < to && toks[k].Kind == TokOpenBrace {
				if resolved := ResolveModuleRef(modName, aliases, cm); resolved != "" {
					refs = append(refs, Reference{Module: resolved, Line: tok.Line, FilePath: path, Kind: kindAt(j)})
				}
				j = k
				continue
			}
		}

		if tok.Kind == TokModule && TokenText(source, tok) == "__MODULE__" {
			if ref, k, ok := selfModuleCall(source, toks, tn, j, selfModuleAt(tok.Line, tok.Start)); ok && (interpSpans == nil || k <= to) {
				ref.FilePath, ref.Kind = path, kindAt(j)
				if interpSpans != nil {
					ref.Arity = -1
					if k-1 < tn {
						ref.Arity = interpArities.Arity(toks[k-1])
					}
				}
				refs = appendCallRefs(refs, tok.Line, ref)
				j = k - 1
			} else {
				// `__MODULE__.Sub` names cm.Sub, not a module Sub.
				_, k := CollectModuleName(source, toks, tn, j)
				j = k - 1
			}
			continue
		}

		if tok.Kind != TokModule || !isUserModule(source, tok) {
			continue
		}

		modName, k := CollectModuleName(source, toks, tn, j)

		// Skip if preceded by % (struct literal already handled above)
		if j > 0 && toks[j-1].Kind == TokPercent {
			j = k - 1
			continue
		}

		// Module.function call
		limit := tn
		if interpSpans != nil {
			limit = to
		}
		if fn := remoteFunctionToken(source, toks, limit, k); fn >= 0 {
			funcName := TokenText(source, toks[fn])
			if !elixirKeyword[funcName] {
				if resolved := ResolveModuleRef(modName, aliases, cm); resolved != "" {
					refs = appendCallRefs(refs, tok.Line, Reference{Module: resolved, Function: funcName, Arity: arityAt(fn), Line: toks[fn].Line, FilePath: path, Kind: kindAt(j)})
				}
			}
			j = fn
			continue
		}

		// Standalone module ref (skip self-references)
		if modName != cm {
			if resolved := ResolveModuleRef(modName, aliases, cm); resolved != "" {
				refs = append(refs, Reference{Module: resolved, Line: tok.Line, FilePath: path, Kind: kindAt(j)})
			}
		}
		j = k - 1
	}
	return refs
}

// isUserModule reports whether a TokModule token names a user-defined module
// (an ASCII uppercase start), as opposed to __MODULE__.
func isUserModule(source []byte, t Token) bool {
	return source[t.Start] >= 'A' && source[t.Start] <= 'Z'
}

// dedupeRefs removes exact duplicate rows from refs, preserving first-occurrence
// order. The same call can appear twice on a line, and injector
// fan-out can repeat a row when a module is
// reached through two paths. Identical rows are indistinguishable to every
// query (no query counts refs; the References handler dedupes by file+line
// anyway), so dropping them cannot change a result. It is worth doing here
// because this runs in the parallel parse workers, while the rows it removes
// would otherwise cost time in the single-threaded SQLite writer.
func dedupeRefs(refs []Reference) []Reference {
	if len(refs) < 2 {
		return refs
	}
	seen := make(map[Reference]struct{}, len(refs))
	out := refs[:0]
	for _, r := range refs {
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

// Exported token-walking helpers shared with the LSP package.

// LineColToOffset converts a 0-based (line, col) pair to a byte offset using
// the LineStarts table from TokenizeFull. Returns -1 if out of range.
func LineColToOffset(lineStarts []int, line, col int) int {
	if line < 0 || line >= len(lineStarts) {
		return -1
	}
	return lineStarts[line] + col
}

// TokenAtOffset returns the index of the token containing byteOffset, or -1
// if the offset falls in a gap between tokens (whitespace) or is out of range.
// Uses binary search for O(log n) lookup.
func TokenAtOffset(tokens []Token, byteOffset int) int {
	lo, hi := 0, len(tokens)-1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		t := tokens[mid]
		if byteOffset < t.Start {
			hi = mid - 1
		} else if byteOffset >= t.End {
			lo = mid + 1
		} else {
			return mid
		}
	}
	return -1
}

func TokenText(source []byte, t Token) string {
	return string(source[t.Start:t.End])
}

func NextSigToken(tokens []Token, n, from int) int {
	for from < n && (tokens[from].Kind == TokEOL || tokens[from].Kind == TokComment) {
		from++
	}
	return from
}

// isValidFuncNameToken reports whether a token kind can appear as a function
// name after def/defp/defmacro/defmacrop/defguard/defguardp/defdelegate.
// In addition to ordinary identifiers (TokIdent), this includes tokens like
// TokDefstruct and TokDefprotocol that are used as function names in the
// stdlib (e.g. `defmacro defstruct(fields)` in Kernel).
func isValidFuncNameToken(kind TokenKind) bool {
	return kind == TokIdent ||
		kind == TokDefstruct || kind == TokDefexception ||
		kind == TokDefprotocol || kind == TokDefimpl
}

func CollectModuleName(source []byte, tokens []Token, n, i int) (string, int) {
	if i >= n || tokens[i].Kind != TokModule {
		return "", i
	}
	// A newline on either side of a dot continues the name. Leave
	// trailing trivia to the caller unless another module segment follows.
	w := NewTokenWalker(source, tokens[:n])
	w.SetPos(i + 1)
	// Most names are one contiguous slice, even across many segments.
	start := tokens[i].Start
	var name strings.Builder
	for w.More() {
		dot := w.NextSigPos()
		if dot >= n || tokens[dot].Kind != TokDot {
			break
		}
		next := NextSigToken(tokens, n, dot+1)
		if next >= n || tokens[next].Kind != TokModule {
			break
		}
		if !OnlyTriviaBetween(source, tokens[i].End, tokens[dot].Start) || !OnlyTriviaBetween(source, tokens[dot].End, tokens[next].Start) {
			break
		}
		if tokens[i].End != tokens[dot].Start || tokens[dot].End != tokens[next].Start {
			name.Write(source[start:tokens[i].End])
			name.WriteByte('.')
			start = tokens[next].Start
		}
		i = next
		w.AdvanceTo(next + 1)
	}
	tail := source[start:tokens[i].End]
	if name.Len() == 0 {
		return string(tail), w.Pos()
	}
	name.Write(tail)
	return name.String(), w.Pos()
}

func CollectParams(source []byte, tokens []Token, n, i int) (int, int, []string, int) {
	if i >= n || tokens[i].Kind != TokOpenParen {
		return 0, 0, nil, i
	}
	return collectParamList(source, tokens, n, i+1, false)
}

// CollectDeclarationParams reads either spelling of a function head, starting
// just after the name. The returned position precedes the guard or body.
func CollectDeclarationParams(source []byte, tokens []Token, n, i int) (int, int, []string, int) {
	if i > 0 && tokens[i-1].Kind == TokAtom && i < n && tokens[i].Kind == TokCloseParen {
		i++
	}
	if i >= 2 {
		if _, right, ok := infixOperator(source, tokens[:n], i-1); ok {
			_, defaults, names, end := collectParamList(source, tokens, n, right, true)
			lhs := ""
			if tokens[i-2].Kind == TokIdent {
				lhs = TokenText(source, tokens[i-2])
			}
			rhs := ""
			if len(names) > 0 {
				rhs = names[0]
			}
			return 2, defaults, []string{lhs, rhs}, end
		}
	}
	if i >= n || tokens[i].Kind == TokComma {
		return 0, 0, nil, i
	}
	if tokens[i].Kind == TokOpenParen {
		return CollectParams(source, tokens, n, i)
	}
	return collectParamList(source, tokens, n, i, true)
}

func collectParamList(source []byte, tokens []Token, n, i int, bare bool) (int, int, []string, int) {
	bracketDepth := 1
	commas := 0
	defaults := 0
	hasContent := false
	var paramNames []string
	currentParamName := ""
	seenDefault := false
	first := NextSigToken(tokens, n, i)
	inKeywords := first < n && isKeywordPairKey(tokens, first)

params:
	for i < n && bracketDepth > 0 {
		tok := tokens[i]
		if bare && bracketDepth == 1 {
			switch tok.Kind {
			case TokWhen, TokDo, TokEnd, TokEOF, TokEOL, TokComment, TokCloseParen, TokCloseBrace, TokCloseBracket:
				break params
			case TokComma:
				if InlineDeclarationBodyStart(source, tokens[:n], i) >= 0 {
					break params
				}
			case TokOther:
				if TokenText(source, tok) == ";" {
					break params
				}
			}
		}
		switch tok.Kind {
		case TokOpenParen, TokOpenBracket, TokOpenBrace:
			bracketDepth++
			hasContent = true
			i++
		case TokOpenAngle, TokFn, TokDo:
			// `<<a, b>>`, and a default `fn a, b -> a end` or
			// `if x do ... end`, whose commas are not between parameters.
			bracketDepth++
			hasContent = true
			i++
		case TokCloseAngle, TokEnd:
			bracketDepth--
			i++
		case TokCloseParen, TokCloseBracket, TokCloseBrace:
			bracketDepth--
			if bracketDepth == 0 {
				if hasContent {
					if seenDefault {
						defaults++
					}
					paramNames = append(paramNames, currentParamName)
				}
				i++
				return commas + boolToInt(hasContent), defaults, paramNames, i
			}
			i++
		case TokComma:
			if bracketDepth == 1 {
				// Trailing keyword pairs are one parameter, a keyword list:
				// `def f(a, b: 1, c: 2)` is f/2.
				next := NextSigToken(tokens, n, i+1)
				if (inKeywords && next < n && isKeywordPairKey(tokens, next)) || (next < n && tokens[next].Kind == TokCloseParen) {
					// The next keyword pair, or a trailing comma.
					i = next
					continue
				}
				commas++
				if seenDefault {
					defaults++
				}
				paramNames = append(paramNames, currentParamName)
				currentParamName = ""
				seenDefault = false
				if next < n && isKeywordPairKey(tokens, next) {
					inKeywords = true
				}
				i = next
				continue
			}
			i++
		case TokBackslash:
			if bracketDepth == 1 {
				seenDefault = true
			}
			hasContent = true
			i++
		case TokIdent:
			if bracketDepth == 1 && currentParamName == "" {
				name := string(source[tok.Start:tok.End])
				if name != "_" {
					currentParamName = name
				}
			}
			hasContent = true
			i++
		case TokOther:
			if bracketDepth == 1 && tok.End-tok.Start == 1 && source[tok.Start] == '=' {
				currentParamName = ""
			}
			hasContent = true
			i++
		case TokEOL, TokComment:
			i++
		default:
			hasContent = true
			i++
		}
	}
	if hasContent {
		if seenDefault {
			defaults++
		}
		paramNames = append(paramNames, currentParamName)
		return commas + 1, defaults, paramNames, i
	}
	return 0, 0, nil, i
}

func FixParamNames(names []string) []string {
	for idx, name := range names {
		if name == "" {
			names[idx] = "arg" + itoa(idx+1)
		}
	}
	return names
}

// isDefinitionToken reports whether kind starts a function definition.
func isDefinitionToken(kind TokenKind) bool {
	switch kind {
	case TokDef, TokDefp, TokDefmacro, TokDefmacrop, TokDefguard, TokDefguardp, TokDefdelegate:
		return true
	}
	return false
}

// callArity returns the arity of the unqualified call whose name is at pos:
// the arguments in its parentheses, or after it with no parentheses
// (trailing keyword pairs are one), one more for a value piped into it and
// one more for a do block. It returns -1 when the tokens do not show the
// arity (a name alone can be a variable or a call with no arguments).
func callArity(source []byte, tokens []Token, n, pos int) int {
	// A qualified call (`Mod.Sub.f`, `conn.f`, `:mod.f`) has its capture `&`
	// or its pipe before the qualifier.
	start := qualifierStart(source, tokens, pos)
	if a := captureSlashArity(source, tokens, n, start, pos); a >= 0 {
		return a
	}
	// Parentheses around the pipe target do not change its arity.
	prev, groups := prevSigToken(tokens, start-1), 0
	for prev >= 0 && tokens[prev].Kind == TokOpenParen {
		groups++
		prev = prevSigToken(tokens, prev-1)
	}
	piped := prev >= 0 && tokens[prev].Kind == TokPipe && pipeReceiverEnd(tokens, n, pos, groups) < 0
	open := pos + 1
	// `f (x)`, with a space, is a call without parentheses of `(x)`.
	if open >= n || tokens[open].Kind != TokOpenParen || tokens[open].Start != tokens[pos].End {
		args := NoParenArgCount(source, tokens, pos)
		if args < 0 && open < n && tokens[open].Kind == TokDo && ownsDoBlock(source, tokens, pos) {
			// `setup do ... end`: the do block is the only argument.
			args = 1
		}
		if args < 0 && FollowsDot(tokens, pos) {
			// `Mod.fun`, `map.key`, and `f(x).key` are calls with no
			// argument.
			args = 0
		}
		if piped {
			// `value |> name`, `value |> name arg`
			return 1 + max(args, 0)
		}
		return args
	}
	args := CallArgCount(source, tokens, open)
	if args < 0 {
		return -1
	}
	if piped {
		args++
	}
	return args
}

// pipeReceiverEnd returns the last token of a receiver before a dot, or -1.
// In x |> ((make(y))).() the receiver, including y, is expanded before x
// and only the final call takes x. Only close groups opened after the pipe.
func pipeReceiverEnd(tokens []Token, n, pos, groups int) int {
	end := pos
	if pos+1 < n && tokens[pos+1].Kind == TokOpenParen && tokens[pos+1].Start == tokens[pos].End {
		if end = matchingClose(tokens[:n], pos+1); end < 0 {
			return -1
		}
	}
	for next := NextSigToken(tokens, n, end+1); next < n; next = NextSigToken(tokens, n, end+1) {
		if tokens[next].Kind == TokDot {
			return end
		}
		if groups == 0 || tokens[next].Kind != TokCloseParen {
			break
		}
		groups--
		end = next
	}
	return -1
}

// IsHeadName reports whether an identifier names a declaration or type head,
// including parenthesized def(run(x), do: x) and multiline heads.
func IsHeadName(tokens []Token, pos int) bool {
	_, ok := HeadKeywordToken(tokens, pos)
	return ok
}

// HeadKeywordToken returns the declaration or typespec attribute token
// introducing the head name at pos.
func HeadKeywordToken(tokens []Token, pos int) (TokenKind, bool) {
	prev := prevSigToken(tokens, pos-1)
	if prev >= 0 && tokens[prev].Kind == TokOpenParen {
		prev = prevSigToken(tokens, prev-1)
	}
	if prev < 0 {
		return 0, false
	}
	k := tokens[prev].Kind
	return k, isDefinitionToken(k) || k == TokAttrSpec || k == TokAttrCallback || k == TokAttrType
}

// BareCall identifies an unqualified call or capture at an identifier.
// A name alone could be a variable. A pipe, capture or do block can make
// it a call even without following arguments. Line-only scans skip counting
// arguments when the call is already unambiguous.
func BareCall(source []byte, tokens []Token, pos int, needArity bool) (int, bool) {
	if FollowsDot(tokens, pos) || IsHeadName(tokens, pos) {
		return -1, false
	}
	paren := pos+1 < len(tokens) && tokens[pos+1].Kind == TokOpenParen
	if !needArity && (paren || startsNoParenArg(source, tokens, pos)) {
		return -1, true
	}
	arity := CallArity(source, tokens, pos)
	return arity, arity >= 0 || paren
}

// CallArity is the arity of the call whose name is tokens[pos]: its
// arguments (a do block is one, trailing keywords are one), one more after a
// pipe, or the N of a capture `&name/N`. -1 when it cannot be read.
func CallArity(source []byte, tokens []Token, pos int) int {
	return callArity(source, tokens, len(tokens), pos)
}

// CallArgCount counts the arguments of the call whose open parenthesis is
// tokens[open]: trailing keyword pairs (`f(a, b: 1, c: 2)`) are one, and a
// do block after the parentheses is one more, unless the call is an
// argument of another call (in `case f(x) do`, the do is case's). It returns
// -1 when the parentheses do not close.
func CallArgCount(source []byte, tokens []Token, open int) int {
	n := len(tokens)
	depth := 0
	args := 0
	inKeywords := false
	argStart := true
	swallowed := false
	closeIdx := -1
	angles := 0 // open bitstrings, whose commas separate segments
scan:
	for i := open + 1; i < n; i++ {
		t := tokens[i]
		switch t.Kind {
		case TokEOL, TokComment:
			continue
		case TokEOF:
			return -1
		case TokOpenAngle, TokCloseAngle:
			angles = bitstringDepth(source, tokens, i, angles)
		}
		if argStart && depth == 0 && angles == 0 && t.Kind != TokCloseParen {
			if splices(source, t) {
				return -1
			}
			argStart = false
			isKey := isKeywordPairKey(tokens, i)
			if !isKey || !inKeywords {
				args++
			}
			if isKey {
				inKeywords = true
			}
		}
		if depth == 0 && angles == 0 && !swallowed && takesTheRest(source, tokens, i) {
			// `f(g a, b)` is f(g(a, b)): the call without parentheses takes
			// the rest of the arguments.
			swallowed = true
		}
		switch t.Kind {
		case TokOpenParen, TokOpenBracket, TokOpenBrace, TokDo, TokFn:
			depth++
		case TokCloseParen, TokCloseBracket, TokCloseBrace, TokEnd:
			if depth == 0 {
				if t.Kind != TokCloseParen {
					return -1
				}
				closeIdx = i
				break scan
			}
			depth--
			if t.Kind == TokEnd && depth == 0 {
				// The do block ends the call without parentheses that
				// took the rest: `f(for x <- l do ... end, g)`.
				swallowed = false
			}
		case TokComma:
			if depth == 0 && angles == 0 && !swallowed {
				argStart = true
			}
		}
	}
	if closeIdx < 0 {
		return -1
	}
	if next := closeIdx + 1; next < n && tokens[next].Kind == TokDo && ownsDoBlock(source, tokens, open-1) {
		args++
	}
	return args
}

// splices reports whether an argument starts with unquote_splicing, which
// gives the call a number of arguments that only the macro knows.
func splices(source []byte, t Token) bool {
	return t.Kind == TokIdent && TokenText(source, t) == "unquote_splicing"
}

// NoParenArgCount counts the arguments of a call written without
// parentheses, `name a, b` or `Mod.name a, b` (trailing keyword pairs are
// one, and a do block that the call owns is one more), with the name at
// tokens[pos]. It returns -1 when the tokens after the name do not start an
// argument on the same line after a space, so the name is not surely such a
// call (`name`, `name.field`, `name[0]`, `name + 1`, `name in list`).
func NoParenArgCount(source []byte, tokens []Token, pos int) int {
	n := len(tokens)
	if !startsNoParenArg(source, tokens, pos) {
		return -1
	}
	j := pos + 1
	depth := 0
	args := 0
	inKeywords := false
	argStart := true
	angles := 0
	swallowed := false
scan:
	for i := j; i < n; i++ {
		t := tokens[i]
		switch t.Kind {
		case TokOpenAngle, TokCloseAngle:
			angles = bitstringDepth(source, tokens, i, angles)
		}
		switch t.Kind {
		case TokComment:
			continue
		case TokEOF:
			break scan
		case TokEOL:
			if depth > 0 || angles > 0 {
				continue
			}
			// A line that ends with a comma, an operator, or a keyword key
			// continues the arguments, and so does one before a line that
			// starts with an operator (a guard: `assert_receive x` then
			// `when y`).
			if prev := prevSigToken(tokens, i-1); prev >= 0 && (tokens[prev].Kind == TokComma || tokens[prev].Kind == TokColon || continuesExpression(source, tokens[prev])) {
				continue
			}
			if next := NextSigToken(tokens, n, i+1); next < n && continuesExpression(source, tokens[next]) {
				continue
			}
			break scan
		}
		if depth == 0 && angles == 0 {
			switch t.Kind {
			case TokDo:
				if ownsDoBlock(source, tokens, pos) {
					args++
				}
				break scan
			case TokEnd, TokCloseParen, TokCloseBracket, TokCloseBrace, TokRightArrow:
				break scan
			}
		}
		if argStart && depth == 0 && angles == 0 {
			if splices(source, t) {
				return -1
			}
			argStart = false
			isKey := isKeywordPairKey(tokens, i)
			if !isKey || !inKeywords {
				args++
			}
			if isKey {
				inKeywords = true
			}
		}
		if depth == 0 && angles == 0 && !swallowed && takesTheRest(source, tokens, i) {
			// `name inner a, b`: the inner call without parentheses takes
			// the rest, so name has one argument more, not two.
			swallowed = true
		}
		switch t.Kind {
		case TokOpenParen, TokOpenBracket, TokOpenBrace, TokDo, TokFn:
			depth++
		case TokCloseParen, TokCloseBracket, TokCloseBrace, TokEnd:
			depth--
			if t.Kind == TokEnd && depth == 0 {
				swallowed = false
			}
		case TokComma:
			if depth == 0 && angles == 0 && !swallowed {
				argStart = true
			}
		}
	}
	return args
}

// startsNoParenArg reports whether the name at tokens[pos] is a call
// without parentheses: an argument starts after a space on the same line
// (`name a`, not `name`, `name.field`, `name[0]`, `name + 1`, `name in list`).
func startsNoParenArg(source []byte, tokens []Token, pos int) bool {
	n := len(tokens)
	switch TokenText(source, tokens[pos]) {
	case "in", "and", "or", "not", "when":
		return false // operators, not calls
	}
	j := pos + 1
	if j >= n || tokens[j].Start == tokens[pos].End {
		return false
	}
	switch tokens[j].Kind {
	case TokIdent:
		switch TokenText(source, tokens[j]) {
		case "in", "and", "or", "when":
			return false
		case "not":
			// `name not x` passes `not x`; `name not in list` is an operator.
			if k := j + 1; k < n && tokens[k].Kind == TokIdent && TokenText(source, tokens[k]) == "in" {
				return false
			}
		}
	case TokModule, TokString, TokHeredoc, TokSigil, TokCharLiteral, TokNumber, TokAtom,
		TokOpenBracket, TokOpenBrace, TokPercent, TokAttr, TokFn,
		TokAttrDoc, TokAttrSpec, TokAttrType, TokAttrCallback, TokAttrBehaviour,
		TokOpenParen: // `if (a or b) and c`: after a space, a bracketed argument
	case TokOpenAngle:
		// `name <<1, 2>>`, but not `name <<< 1`.
		if bitstringDepth(source, tokens, j, 0) == 0 {
			return false
		}
	case TokAlias, TokImport, TokRequire, TokUse:
		// A variable with a directive's name: `if alias = find(x) do`.
	case TokOther:
		// A capture (`name &other/1`, `name &(&1 + 1)`), a negation
		// (`name !x`), a pin (`name ^ref`), or a signed argument. Elixir
		// parses `name -1` as a call and `name - 1` as subtraction.
		switch TokenText(source, tokens[j]) {
		case "&", "!", "^", "+", "-":
		default:
			return false
		}
		if j+1 >= n || tokens[j+1].Start != tokens[j].End {
			return false
		}
		// An operand follows, not a second operator character: `x != y`
		// and `x && y` are operators after a variable. `!!x` negates twice.
		switch tokens[j+1].Kind {
		case TokIdent, TokModule, TokOpenParen, TokNumber, TokAtom, TokAttr:
		case TokOther:
			if TokenText(source, tokens[j]) != "!" || TokenText(source, tokens[j+1]) != "!" {
				return false
			}
		default:
			return false
		}
	default:
		return false
	}
	return true
}

// bitstringDepth returns the count of open bitstrings after tokens[i], a
// `<<` or `>>`, when angles were open before it. `<<<` and `>>>` (Bitwise)
// tokenize as `<<` or `>>` with an operator byte right after; they open and
// close nothing, nor does a `>>` with no `<<` open.
func bitstringDepth(source []byte, tokens []Token, i, angles int) int {
	if i+1 < len(tokens) && tokens[i+1].Kind == TokOther && tokens[i+1].Start == tokens[i].End {
		// `<<<`, `<<~`, and `>>>` are operators; `<<&1` and `<<^a` open a
		// bitstring.
		switch c := source[tokens[i+1].Start]; {
		case tokens[i].Kind == TokOpenAngle && (c == '<' || c == '~'),
			tokens[i].Kind == TokCloseAngle && c == '>':
			return angles
		}
	}
	if tokens[i].Kind == TokOpenAngle {
		return angles + 1
	}
	if angles > 0 {
		return angles - 1
	}
	return angles
}

// ownsDoBlock reports whether a do block after the call whose name is
// tokens[name] is the call's. Elixir gives a do block to the outermost call
// without parentheses of its expression: in `if x = f(a) do` and in
// `case f(a) || g(b) do` it is the if's or the case's. So the call owns the
// block when no such call comes before it in its statement (`x = f(a) do`
// does own it).
func ownsDoBlock(source []byte, tokens []Token, name int) bool {
	k := qualifierStart(source, tokens, name)
	depth := 0
	for j := k - 1; j >= 0; j-- {
		t := tokens[j]
		switch t.Kind {
		case TokEnd:
			// In outer arg, fn -> ... end, value do, the block belongs
			// to outer. Skip the preceding argument, including nested
			// blocks, just as for a bracketed argument.
			if depth == 0 && tokens[j+1].Kind != TokComma {
				return true
			}
			depth++
			continue
		case TokDo, TokFn:
			if depth == 0 {
				return true
			}
			depth--
			continue
		case TokCloseParen, TokCloseBracket, TokCloseBrace:
			depth++
			continue
		case TokOpenParen, TokOpenBracket, TokOpenBrace:
			if depth == 0 {
				return true // the start of a bracket is the start of the expression
			}
			depth--
			continue
		}
		if depth > 0 {
			continue
		}
		switch t.Kind {
		case TokComment:
			continue
		case TokEOL:
			// A line that ends with an operator or a comma goes on, and so
			// does one before a line that starts with an operator (`when`,
			// `|>`, `<-` in a with).
			if prev := prevSigToken(tokens, j-1); prev >= 0 && (tokens[prev].Kind == TokComma || tokens[prev].Kind == TokColon || continuesExpression(source, tokens[prev])) {
				continue
			}
			if next := NextSigToken(tokens, len(tokens), j+1); next < len(tokens) && continuesExpression(source, tokens[next]) {
				continue
			}
			return true
		case TokRightArrow:
			return true
		case TokDef, TokDefp, TokDefmacro, TokDefmacrop, TokDefguard, TokDefguardp,
			TokDefmodule, TokDefprotocol, TokDefimpl:
			// `def name(a) do`: the do is the def's.
			return false
		case TokIdent:
			if startsNoParenArg(source, tokens, j) {
				return false
			}
		}
	}
	return true
}

// isKeywordPairKey reports whether tokens[i] is the key of a keyword pair: a
// name, a capitalized word, a quoted string, or an operator, right before
// its colon (`a: 1`, `CONFIG: c`, `"a b": 1`, `+: 2`).
func isKeywordPairKey(tokens []Token, i int) bool {
	if i+1 >= len(tokens) || tokens[i+1].Kind != TokColon || tokens[i+1].Start != tokens[i].End {
		return false
	}
	switch tokens[i].Kind {
	case TokIdent, TokModule, TokString, TokOther:
		return true
	}
	return false
}

// takesTheRest reports whether tokens[i] starts a call without parentheses,
// which takes the rest of the arguments it is in: a name with an argument
// after a space, or a definition or directive (`defimpl P, for: X do`).
func takesTheRest(source []byte, tokens []Token, i int) bool {
	switch tokens[i].Kind {
	case TokIdent:
		return startsNoParenArg(source, tokens, i)
	case TokDef, TokDefp, TokDefmacro, TokDefmacrop, TokDefguard, TokDefguardp, TokDefdelegate,
		TokDefmodule, TokDefprotocol, TokDefimpl, TokAlias, TokImport, TokRequire, TokUse:
		return i+1 < len(tokens) && tokens[i+1].Start > tokens[i].End && tokens[i+1].Kind != TokEOL
	}
	return false
}

// continuesExpression reports whether a binary operator token joins the
// expression on its line to the one on the next or the last line.
func continuesExpression(source []byte, t Token) bool {
	switch t.Kind {
	case TokOther, TokPipe, TokLeftArrow, TokDoubleColon, TokAssoc, TokBackslash, TokWhen:
		return true
	case TokIdent:
		switch TokenText(source, t) {
		case "when", "and", "or", "in":
			return true
		}
	}
	return false
}

// qualifierStart returns the index of the first token of the qualified name
// at tokens[pos]: the module, variable, or Erlang atom of `Mod.Sub.f`,
// `conn.f`, or `:mod.f`, or pos itself when the name is not qualified.
func qualifierStart(source []byte, tokens []Token, pos int) int {
	start := pos
	for start >= 2 {
		dot := prevSigToken(tokens, start-1)
		if dot < 1 || tokens[dot].Kind != TokDot {
			break
		}
		receiver := prevSigToken(tokens, dot-1)
		if receiver < 0 {
			break
		}
		switch tokens[receiver].Kind {
		case TokModule, TokIdent, TokAtom, TokAttr:
			start = receiver
			continue
		case TokCloseParen:
			// A call's result: `Mix.shell().info()`.
			if open := matchingOpen(tokens, receiver); open > 0 && tokens[open-1].Kind == TokIdent && tokens[open-1].End == tokens[open].Start {
				start = open - 1
				continue
			}
		}
		break
	}
	return start
}

// matchingOpen returns the index of the bracket that tokens[close] closes,
// or -1.
func matchingOpen(tokens []Token, close int) int {
	depth := 0
	for j := close; j >= 0; j-- {
		switch tokens[j].Kind {
		case TokCloseParen, TokCloseBracket, TokCloseBrace:
			depth++
		case TokOpenParen, TokOpenBracket, TokOpenBrace:
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

// matchingClose returns the index of the bracket that closes tokens[open],
// or -1.
func matchingClose(tokens []Token, open int) int {
	depth := 0
	for j := open; j < len(tokens); j++ {
		switch tokens[j].Kind {
		case TokOpenParen, TokOpenBracket, TokOpenBrace:
			depth++
		case TokCloseParen, TokCloseBracket, TokCloseBrace:
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

// prevSigToken returns the index of the last token at or before i that is
// not an end of line or a comment, or -1.
func prevSigToken(tokens []Token, i int) int {
	for i >= 0 && (tokens[i].Kind == TokEOL || tokens[i].Kind == TokComment) {
		i--
	}
	return i
}

// captureSlashArity is the N of a capture `&name/N`, `&Mod.name/N`, or one in
// parentheses (`&(Mod.name/N)`), where the name is tokens[pos] and its
// qualifier starts at tokens[start]; -1 for anything else.
func captureSlashArity(source []byte, tokens []Token, n, start, pos int) int {
	isAmp := func(i int) bool {
		return i >= 0 && tokens[i].Kind == TokOther && TokenText(source, tokens[i]) == "&"
	}
	if pos+2 >= n || tokens[pos+1].Kind != TokOther || TokenText(source, tokens[pos+1]) != "/" {
		return -1
	}
	num := NextSigToken(tokens, n, pos+2)
	if num >= n || tokens[num].Kind != TokNumber {
		return -1
	}
	// Require every opening parenthesis after & to close immediately
	// after the arity, so division inside a larger capture stays division.
	left, right := prevSigToken(tokens, start-1), num+1
	for left >= 0 && tokens[left].Kind == TokOpenParen {
		right = NextSigToken(tokens, n, right)
		if right >= n || tokens[right].Kind != TokCloseParen {
			return -1
		}
		left = prevSigToken(tokens, left-1)
		right++
	}
	if !isAmp(left) {
		return -1
	}
	a := 0
	for _, c := range TokenText(source, tokens[num]) {
		if c < '0' || c > '9' {
			return -1
		}
		a = a*10 + int(c-'0')
	}
	return a
}

// InterpCallArity is the arity of the call whose name is the token name of
// the #{} stream, or -1. That stream holds no brackets, so the innermost
// interpolation around the name is tokenized on its own, and the call is
// read there as it is anywhere else. For many names, use an InterpArities.
func InterpCallArity(source []byte, spans []Span, name Token) int {
	r := InterpArities{Source: source, Spans: spans}
	return r.Arity(name)
}

// InterpArities reads the arities of the calls of one file's #{} stream
// (see InterpCallArity), and tokenizes each interpolation once.
type InterpArities struct {
	Source []byte
	Spans  []Span // InterpSpans: ordered by End, an inner one first

	cached int // the span that toks holds, +1 (0: none)
	toks   []Token
}

// Arity is InterpCallArity of name.
func (r *InterpArities) Arity(name Token) int {
	spans := r.Spans
	// Spans nest or do not meet, and are ordered by End, so the innermost
	// one around the name is the first that ends at or after it and starts
	// before it.
	best := -1
	for i := sort.Search(len(spans), func(i int) bool { return spans[i].End >= name.End }); i < len(spans); i++ {
		if spans[i].Start <= name.Start {
			best = i
			break
		}
	}
	if best < 0 {
		return -1
	}
	sp := spans[best]
	frag := r.Source[sp.Start:sp.End]
	if r.cached != best+1 {
		r.cached, r.toks = best+1, Tokenize(frag)
	}
	toks := r.toks
	at := name.Start - sp.Start
	idx := TokenAtOffset(toks, at)
	if idx < 0 || toks[idx].Start != at || toks[idx].Kind != TokIdent {
		return -1
	}
	return callArity(frag, toks, len(toks), idx)
}

// TupleKeyArity reads the explicit pair {:name, N} equivalent to name: N.
// The caller determines whether this pair belongs to an import list.
func TupleKeyArity(source []byte, toks []Token, key int) int {
	if prev := prevSigToken(toks, key-1); prev < 0 || toks[prev].Kind != TokOpenBrace {
		return -1
	}
	n := len(toks)
	comma := NextSigToken(toks, n, key+1)
	if comma >= n || toks[comma].Kind != TokComma {
		return -1
	}
	num := NextSigToken(toks, n, comma+1)
	if num >= n || toks[num].Kind != TokNumber {
		return -1
	}
	closeIdx := NextSigToken(toks, n, num+1)
	if closeIdx >= n || toks[closeIdx].Kind != TokCloseBrace {
		return -1
	}
	if a, err := strconv.Atoi(TokenText(source, toks[num])); err == nil {
		return a
	}
	return -1
}

// keywordArity is the N of a keyword key `name: N` at toks[key], as in an
// only: list, or -1.
func keywordArity(source []byte, toks []Token, n, key int) int {
	if key+1 >= n || toks[key+1].Kind != TokColon {
		return -1
	}
	if j := NextSigToken(toks, n, key+2); j < n && toks[j].Kind == TokNumber {
		if a, err := strconv.Atoi(TokenText(source, toks[j])); err == nil {
			return a
		}
	}
	return -1
}

// OnlyTriviaBetween reports whether source[from:to] contains only whitespace
// and Elixir line comments. In the reduced #{} interpolation token stream,
// omitted brackets and operators sit between adjacent stream tokens.
func OnlyTriviaBetween(source []byte, from, to int) bool {
	if from == to {
		return true
	}
	if from < 0 || to > len(source) || from > to {
		return false
	}
	for i := from; i < to; i++ {
		switch source[i] {
		case ' ', '\t', '\r', '\n':
		case '#':
			for i++; i < to && source[i] != '\n'; i++ {
			}
		default:
			return false
		}
	}
	return true
}

// FollowsDot reports whether a name is qualified, including across comments
// and line breaks between the dot and the name.
func FollowsDot(tokens []Token, pos int) bool {
	prev := prevSigToken(tokens, pos-1)
	return prev >= 0 && tokens[prev].Kind == TokDot
}

// FollowsDotAt is FollowsDot that also rejects omitted punctuation in the
// reduced #{} interpolation token stream.
func FollowsDotAt(source []byte, tokens []Token, pos int) bool {
	prev := prevSigToken(tokens, pos-1)
	return prev >= 0 && tokens[prev].Kind == TokDot && OnlyTriviaBetween(source, tokens[prev].End, tokens[pos].Start)
}

// InsideUnquote reports whether offset lies inside an active unquote(...) or
// unquote_splicing(...) expression after quoteStart, including inside a #{}
// string interpolation within the quote.
func InsideUnquote(source []byte, tokens []Token, interpSpans []Span, quoteStart, offset int) bool {
	return InsideUnquoteRange(source, tokens, interpSpans, TokenAtOffset(tokens, quoteStart), len(tokens), offset)
}

// InsideUnquoteRange is InsideUnquote bounded to the half-open quote body
// tokens[from:limit). In Elixir, any nested quote's body sets unquote=false
// for the outer quote (while the nested quote's options remain in the outer
// quote), and an unquote expression may itself contain a new quote.
func InsideUnquoteRange(source []byte, tokens []Token, interpSpans []Span, from, limit, offset int) bool {
	if from < 0 || from >= limit || limit > len(tokens) {
		return false
	}
	if active, blocked := insideUnquoteTokens(source, tokens, from, limit, offset); active || blocked {
		return active
	}
	quoteStart := tokens[from].Start
	if tokIdx := TokenAtOffset(tokens[:limit], offset); tokIdx >= from && tokens[tokIdx].Start < offset {
		for _, sp := range interpSpans {
			if sp.Start >= quoteStart && sp.Start <= offset && offset < sp.End {
				frag := source[sp.Start:sp.End]
				fragToks := Tokenize(frag)
				active, _ := insideUnquoteTokens(frag, fragToks, 0, len(fragToks), offset-sp.Start)
				if active {
					return true
				}
			}
		}
	}
	return false
}

// insideUnquoteTokens reports (active, blocked), where blocked means offset
// lies inside a nested quote's body (which suppresses outer unquoting even
// inside a #{} string interpolation).
func insideUnquoteTokens(source []byte, tokens []Token, from, limit, offset int) (active, blocked bool) {
	if from < 0 || from >= limit {
		return false, false
	}
	w := NewTokenWalker(source, tokens[:limit])
	w.SetPos(from)
	for w.More() && w.Current().Start < offset {
		pos := w.Pos()
		if w.CurrentKind() == TokIdent && !FollowsDotAt(source, tokens, pos) {
			switch w.CurrentText() {
			case "quote":
				innerStart, innerEnd, _ := ScanQuoteBodyWithOptions(source, tokens[:limit], pos+1)
				if innerStart < innerEnd {
					if offset >= tokens[innerStart].Start && offset < tokens[innerEnd-1].End {
						return false, true
					}
					if offset >= tokens[innerEnd-1].End {
						w.AdvanceTo(innerEnd)
						continue
					}
				}
			case "unquote", "unquote_splicing":
				w.Advance()
				if !w.More() || w.CurrentKind() != TokOpenParen {
					continue
				}
				if end := matchingClose(tokens[:limit], w.Pos()); end >= 0 {
					if tokens[end].End > offset {
						if inCallerQuoteTokens(source, tokens, w.Pos()+1, end, offset) {
							return false, true
						}
						return true, false
					}
					w.AdvanceTo(end + 1)
				}
				continue
			}
		}
		w.Advance()
	}
	return false, false
}

func inCallerQuoteTokens(source []byte, tokens []Token, from, limit, offset int) bool {
	if from >= limit {
		return false
	}
	w := NewTokenWalker(source, tokens[:limit])
	w.SetPos(from)
	for w.More() && w.Current().Start <= offset {
		pos := w.Pos()
		w.Advance()
		if tokens[pos].Kind != TokIdent || FollowsDotAt(source, tokens, pos) || TokenText(source, tokens[pos]) != "quote" {
			continue
		}
		qStart, qEnd, allow := ScanQuoteBodyWithOptions(source, tokens[:limit], pos+1)
		if qStart >= qEnd {
			continue
		}
		if offset >= tokens[qStart].Start && offset < tokens[qEnd-1].End {
			if !allow {
				return true
			}
			active, _ := insideUnquoteTokens(source, tokens, qStart, qEnd, offset)
			return !active
		}
		if offset >= tokens[qEnd-1].End {
			w.AdvanceTo(qEnd)
		}
	}
	return false
}

// remoteFunctionToken accepts a line break on either side of the dot.
func remoteFunctionToken(source []byte, tokens []Token, n, afterModule int) int {
	dot := NextSigToken(tokens, n, afterModule)
	if dot < n && tokens[dot].Kind == TokDot && (afterModule == 0 || OnlyTriviaBetween(source, tokens[afterModule-1].End, tokens[dot].Start)) {
		fn := NextSigToken(tokens, n, dot+1)
		if fn < n && tokens[fn].Kind == TokIdent && OnlyTriviaBetween(source, tokens[dot].End, tokens[fn].Start) {
			return fn
		}
	}
	return -1
}

// selfModuleCall reads `__MODULE__.fun` or `__MODULE__.Sub.fun` at toks[i],
// a call of a function of cm (or of a module nested in it). k is the token
// after the function name. ok is false outside a module and for a
// `__MODULE__` that no function call follows.
func selfModuleCall(source []byte, toks []Token, n, i int, cm string) (ref Reference, k int, ok bool) {
	if cm == "" {
		return Reference{}, i, false
	}
	modName, k := CollectModuleName(source, toks, n, i)
	fn := remoteFunctionToken(source, toks, n, k)
	if fn < 0 {
		return Reference{}, i, false
	}
	funcName := TokenText(source, toks[fn])
	if elixirKeyword[funcName] {
		return Reference{}, i, false
	}
	return Reference{Module: cm + strings.TrimPrefix(modName, "__MODULE__"), Function: funcName, Arity: callArity(source, toks, n, fn), Line: toks[fn].Line}, fn + 1, true
}

// StructFunctions are the functions that defstruct and defexception define:
// __struct__/0 and __struct__/1, with the parameter name Kernel gives the
// second.
var StructFunctions = [2]struct {
	Arity  int
	Params string
}{{0, ""}, {1, "kv"}}

func appendStructDefs(defs []Definition, module, path string, line int, kind string) []Definition {
	for _, f := range StructFunctions {
		defs = append(defs, Definition{
			Module:   module,
			Function: "__struct__",
			Arity:    f.Arity,
			Line:     line,
			FilePath: path,
			Kind:     kind,
			Params:   f.Params,
		})
	}
	return defs
}

// DeriveProtocols returns the protocols, as written, that an `@derive` value
// starting at tokens[from] names: `P`, `{P, opts}`, `[P, {Q, opts}]`, with or
// without parentheses. Modules in the options are not protocols.
func DeriveProtocols(source []byte, tokens []Token, n, from int) []string {
	var out []string
	// stack holds the open brackets inside the value. A protocol is a module
	// that is the value itself, an element of the outer list, or the first
	// element of a tuple in one of those places.
	var stack []TokenKind
	outer := func() int {
		// The number of brackets that do not count: a leading parenthesis.
		if len(stack) > 0 && stack[0] == TokOpenParen {
			return 1
		}
		return 0
	}
	prevSig := TokAttr
	for k := from; k < n; k++ {
		kind := tokens[k].Kind
		switch kind {
		case TokEOF:
			return out
		case TokEOL, TokComment:
			if len(stack) == 0 {
				return out
			}
			continue
		case TokOpenParen, TokOpenBracket, TokOpenBrace:
			stack = append(stack, kind)
		case TokCloseParen, TokCloseBracket, TokCloseBrace:
			if len(stack) == 0 {
				return out
			}
			stack = stack[:len(stack)-1]
		case TokModule:
			name, next := CollectModuleName(source, tokens, n, k)
			if name != "" && derivePosition(stack[outer():], prevSig) {
				out = append(out, name)
			}
			if next > k {
				k = next - 1
			}
			prevSig = TokModule
			continue
		}
		prevSig = kind
	}
	return out
}

// derivePosition reports whether a module at this nesting, after prevSig, is
// a protocol in an @derive value.
func derivePosition(stack []TokenKind, prevSig TokenKind) bool {
	switch len(stack) {
	case 0:
		return prevSig == TokAttr || prevSig == TokOpenParen
	case 1:
		switch stack[0] {
		case TokOpenBracket:
			return prevSig == TokOpenBracket || prevSig == TokComma
		case TokOpenBrace:
			return prevSig == TokOpenBrace
		}
	case 2:
		return stack[0] == TokOpenBracket && stack[1] == TokOpenBrace && prevSig == TokOpenBrace
	}
	return false
}
