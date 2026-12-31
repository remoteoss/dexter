package parser

import (
	"bytes"
	"strings"
)

// StaticDeclarationName returns the literal name declared by a function,
// type, spec, or callback token. A computed macro name is unknown unless
// unquote wraps a literal atom.
func StaticDeclarationName(source []byte, tokens []Token, n, declarationIdx int) (name string, nameIdx int, ok bool) {
	if declarationIdx < 0 || declarationIdx >= n {
		return "", n, false
	}

	nameIdx = NextSigToken(tokens, n, declarationIdx+1)
	if nameIdx >= n {
		return "", nameIdx, false
	}

	switch tokens[declarationIdx].Kind {
	case TokDef, TokDefp, TokDefmacro, TokDefmacrop, TokDefguard, TokDefguardp, TokDefdelegate:
		if tokens[nameIdx].Kind == TokOpenParen {
			nameIdx = NextSigToken(tokens, n, nameIdx+1)
			if nameIdx >= n {
				return "", nameIdx, false
			}
		}
		if op, _, ok := infixOperator(source, tokens[:n], nameIdx+1); ok {
			return op, nameIdx + 1, true
		}
		if !isValidFuncNameToken(tokens[nameIdx].Kind) {
			return "", nameIdx, false
		}
	case TokAttrType, TokAttrSpec, TokAttrCallback:
		if tokens[nameIdx].Kind != TokIdent {
			return "", nameIdx, false
		}
	default:
		return "", nameIdx, false
	}

	name = TokenText(source, tokens[nameIdx])
	if name == "unquote" && nameIdx+1 < n && tokens[nameIdx+1].Kind == TokOpenParen {
		at := NextSigToken(tokens, n, nameIdx+2)
		close := NextSigToken(tokens, n, at+1)
		if close < n && tokens[at].Kind == TokAtom && tokens[close].Kind == TokCloseParen {
			raw := TokenText(source, tokens[at])[1:]
			if len(raw) > 1 && (raw[0] == '"' || raw[0] == '\'') {
				if strings.Contains(raw, "\\") || strings.Contains(raw, "#{") || raw[len(raw)-1] != raw[0] {
					return "", nameIdx, false
				}
				raw = raw[1 : len(raw)-1]
			}
			return raw, at, true
		}
	}
	if name == "unquote" || name == "unquote_splicing" {
		return "", nameIdx, false
	}
	return name, nameIdx, true
}

// infixOperator reads a complete operator after its left operand.
func infixOperator(source []byte, tokens []Token, i int) (string, int, bool) {
	if i >= len(tokens) {
		return "", i, false
	}
	t := tokens[i]
	switch t.Kind {
	case TokIdent:
		switch TokenText(source, t) {
		case "and", "or", "in":
		default:
			return "", i, false
		}
	case TokOther, TokPipe:
	default:
		return "", i, false
	}
	end := i + 1
	if t.Kind == TokOther {
		for end < len(tokens) && tokens[end].Kind == TokOther && tokens[end].Start == tokens[end-1].End {
			end++
		}
	}
	op := string(source[t.Start:tokens[end-1].End])
	switch op {
	case "+", "-":
		if i > 0 && tokens[i-1].End < t.Start && end < len(tokens) && tokens[end].Start == t.End {
			return "", i, false
		}
	case "~>>", "<<~", "<~>", "<~", "~>", "<<<", ">>>", "^^^", "&&&", "|||", "|>", "<|>", "++", "--", "+++", "---", "<>", "*", "/", "**", "==", "!=", "===", "!==", "<", ">", "<=", ">=", "=~", "&&", "||", "and", "or", "in", "..", "//", "|":
	default:
		return "", i, false
	}
	return op, end, true
}

// IsStatementBoundaryToken reports whether kind starts a new statement or closes
// the current one, so forward scans should stop before consuming later syntax.
func IsStatementBoundaryToken(kind TokenKind) bool {
	switch kind {
	case TokEOF, TokEnd,
		TokDefmodule, TokDefprotocol, TokDefimpl,
		TokDef, TokDefp, TokDefmacro, TokDefmacrop,
		TokDefguard, TokDefguardp, TokDefdelegate,
		TokAttrType, TokAttrCallback:
		return true
	}
	return false
}

func isSemicolon(source []byte, t Token) bool {
	return t.Kind == TokOther && t.End == t.Start+1 && source[t.Start] == ';'
}

// ScanFunctionHeadEnd finds the block's `do`, the comma before `do:`, or the
// end of a bodyless head. Start after the `def` or after parsed parameters.
func ScanFunctionHeadEnd(source []byte, tokens []Token, from int) int {
	if from > 0 && from < len(tokens) && isDefinitionToken(tokens[from-1].Kind) && tokens[from].Kind == TokOpenParen {
		from++
	}
	return scanDeclarationHeadEnd(source, tokens, from, false)
}

// ScanModuleHeadEnd also reads options before the body (`defimpl P, for: T`).
func ScanModuleHeadEnd(source []byte, tokens []Token, from int) int {
	return scanDeclarationHeadEnd(source, tokens, from, true)
}

func scanDeclarationHeadEnd(source []byte, tokens []Token, from int, moduleOptions bool) int {
	w := NewTokenWalker(source, tokens)
	w.SetPos(from)
	last := -1
	guard := false
	for w.More() {
		kind := w.CurrentKind()
		switch kind {
		case TokDo:
			if w.AtBalancedPoint() {
				return w.Pos()
			}
		case TokComma:
			if w.AtBalancedPoint() && InlineDeclarationBodyStart(source, tokens, w.Pos()) >= 0 {
				return w.Pos()
			}
		case TokOther:
			if w.AtBalancedPoint() && w.CurrentText() == ";" {
				return w.Pos()
			}
		case TokWhen:
			guard = guard || w.AtBalancedPoint()
		case TokEOL:
			if w.AtBalancedPoint() {
				next := NextSigToken(tokens, w.N, w.Pos()+1)
				continued := next < w.N && (tokens[next].Kind == TokDo || tokens[next].Kind == TokWhen ||
					last >= 0 && (tokens[last].Kind == TokComma || tokens[last].Kind == TokColon) ||
					(guard || moduleOptions) && declarationExpressionContinues(source, tokens, last, next))
				if !continued {
					return w.Pos()
				}
				w.AdvanceTo(next)
			} else {
				w.Advance()
			}
			continue
		case TokComment:
			w.Advance()
			continue
		case TokEOF:
			return w.Pos()
		}
		last = w.Pos()
		w.Advance()
	}
	return w.Pos()
}

// InlineDeclarationBodyStart returns the first expression token after `, do:` or
// -1 if the head terminator does not introduce an inline body.
func InlineDeclarationBodyStart(source []byte, tokens []Token, headEnd int) int {
	n := len(tokens)
	if headEnd >= n || tokens[headEnd].Kind != TokComma {
		return -1
	}
	do := NextSigToken(tokens, n, headEnd+1)
	if do+1 < n && tokens[do].Kind == TokIdent && tokens[do+1].Kind == TokColon &&
		TokenText(source, tokens[do]) == "do" {
		return NextSigToken(tokens, n, do+2)
	}
	return -1
}

func inlineBindingStart(source []byte, tokens []Token, start int) bool {
	if start < 0 || start >= len(tokens) || tokens[start].Kind != TokOpenParen {
		return false
	}
	colon := prevSigToken(tokens, start-1)
	if colon < 1 || tokens[colon].Kind != TokColon || tokens[colon-1].Kind != TokIdent {
		return false
	}
	switch TokenText(source, tokens[colon-1]) {
	case "do", "else", "after", "rescue", "catch":
		return true
	}
	return false
}

// PipeTargets are the names and receivers resolved before a grouped left
// operand. In (import M; x) |> f(g()), g sees the import but f does not.
type PipeTargets []Span

func (targets PipeTargets) Contains(offset int) bool {
	for _, target := range targets {
		if offset < target.Start {
			break
		}
		if offset < target.End {
			return true
		}
	}
	return false
}

func (targets *PipeTargets) add(source []byte, tokens []Token, from int) {
	w := NewTokenWalker(source, tokens)
	w.SetPos(from)
	w.SkipToNextSig()
	open := -1
	for w.CurrentKind() == TokOpenParen {
		open = w.Pos()
		w.Advance()
		w.SkipToNextSig()
	}
	if !w.More() {
		return
	}
	name := w.Pos()
	last := name
	switch w.CurrentKind() {
	case TokModule:
		_, dot := CollectModuleName(source, tokens, len(tokens), name)
		if fn := remoteFunctionToken(source, tokens, len(tokens), dot); fn >= 0 {
			last = fn
		}
	case TokFn:
		last = ScanBlockEnd(tokens, name) - 1
	case TokOther:
		// The entire capture in (&f(&1, g())).(h()) is the receiver.
		// Only the explicit argument h() sees the left operand's imports.
		if open >= 0 && w.CurrentText() == "&" {
			if close := matchingClose(tokens, open); close >= 0 {
				last = close
			}
		}
	}
	if end := pipeReceiverEnd(tokens, len(tokens), last, w.Depth()); end >= 0 {
		last = end
	}
	*targets = append(*targets, Span{tokens[name].Start, tokens[last].End})
}

// ScanInlineBindings returns the token past a grouped keyword body and
// any pipe targets that use the outer bindings. Ordinary parentheses do
// not introduce a scope.
func ScanInlineBindings(source []byte, tokens []Token, start int) (end int, targets PipeTargets) {
	if !inlineBindingStart(source, tokens, start) {
		return 0, nil
	}
	end = scanExpressionEnd(source, tokens, start, &targets)
	return end, targets
}

// ScanDeclarationBody returns the half-open token range of a body given the
// result of a declaration head scan. For a block, end is just after its `end`.
// An inline declaration with options but no body has an empty range at the
// end of those options, so callers can still skip the entire declaration.
func ScanDeclarationBody(source []byte, tokens []Token, headEnd int) (start, end int) {
	if headEnd >= len(tokens) {
		return headEnd, headEnd
	}
	switch tokens[headEnd].Kind {
	case TokDo:
		return headEnd + 1, ScanBlockEnd(tokens, headEnd)
	case TokComma:
		if start = InlineDeclarationBodyStart(source, tokens, headEnd); start >= 0 {
			return start, scanDeclarationExpressionEnd(source, tokens, start)
		}
		end = scanDeclarationExpressionEnd(source, tokens, NextSigToken(tokens, len(tokens), headEnd+1))
		return end, end
	default:
		return headEnd, headEnd
	}
}

// ScanBlockEnd returns the token after the end of a block starting at an
// opening `do` or `fn`, or the end of the stream for an incomplete block.
func ScanBlockEnd(tokens []Token, open int) int {
	w := NewTokenWalker(nil, tokens)
	w.SetPos(open)
	w.Advance()
	for w.More() && w.BlockDepth() > 0 {
		w.Advance()
	}
	return w.Pos()
}

func scanDeclarationExpressionEnd(source []byte, tokens []Token, from int) int {
	return scanExpressionEnd(source, tokens, from, nil)
}

func scanExpressionEnd(source []byte, tokens []Token, from int, targets *PipeTargets) int {
	w := NewTokenWalker(source, tokens)
	w.SetPos(from)
	last := -1
	pipedGroup := targets != nil
	for w.More() {
		tok := w.Current()
		if w.AtBalancedPoint() {
			switch tok.Kind {
			case TokComma:
				if targets != nil {
					return w.Pos()
				}
			case TokPipe:
				if pipedGroup {
					targets.add(source, tokens, w.Pos()+1)
				}
			case TokEOL:
				next := NextSigToken(tokens, w.N, w.Pos()+1)
				if !declarationExpressionContinues(source, tokens, last, next) {
					return w.Pos()
				}
				w.AdvanceTo(next)
				continue
			case TokEnd, TokCloseParen, TokCloseBracket, TokCloseBrace, TokCloseAngle:
				return w.Pos()
			case TokOther, TokIdent:
				if tok.Kind == TokOther && w.CurrentText() == ";" {
					return w.Pos()
				}
				// In (import M; x) == y |> f(), f sees M. Read the
				// complete operator since <> binds more tightly than |>.
				if pipedGroup && !FollowsDot(tokens, w.Pos()) {
					if op, end, ok := infixOperator(source, tokens, w.Pos()); ok {
						switch op {
						case "==", "!=", "===", "!==", "<", ">", "<=", ">=", "=~", "&&", "||", "&&&", "|||", "and", "or", "|":
							pipedGroup = false
						}
						last = end - 1
						w.AdvanceTo(end)
						continue
					}
				}
			}
		}
		if tok.Kind == TokEOF || (tok.Kind == TokEnd && w.BlockDepth() == 0) {
			break
		}
		if tok.Kind != TokEOL && tok.Kind != TokComment {
			last = w.Pos()
		}
		w.Advance()
	}
	if w.Depth() > 0 {
		return recoverDeclarationEnd(source, tokens, from, w.Pos())
	}
	return w.Pos()
}

// An unfinished expression in an editor can reach the enclosing end or
// EOF with brackets still open. Only then use indentation to recover a
// sibling declaration. Complete expressions never depend on formatting.
func recoverDeclarationEnd(source []byte, tokens []Token, from, limit int) int {
	indent := func(at int) int {
		start := bytes.LastIndexByte(source[:at], '\n') + 1
		i := start
		for i < at && (source[i] == ' ' || source[i] == '\t') {
			i++
		}
		return i - start
	}
	base := indent(tokens[from].Start)
	w := NewTokenWalker(source, tokens[:limit])
	w.SetPos(from)
	for ; w.More(); w.Advance() {
		if w.BlockDepth() == 0 && w.CurrentKind() == TokEOL {
			next := w.Pos() + 1
			if next < limit && IsStatementBoundaryToken(tokens[next].Kind) && indent(tokens[next].Start) <= base {
				return w.Pos()
			}
		}
	}
	return limit
}

func declarationExpressionContinues(source []byte, tokens []Token, last, next int) bool {
	if next >= len(tokens) || IsStatementBoundaryToken(tokens[next].Kind) {
		return false
	}
	if last >= 0 {
		prev := tokens[last]
		switch prev.Kind {
		case TokComma, TokColon, TokDot:
			return true
		case TokIdent:
			if TokenText(source, prev) == "not" && !FollowsDot(tokens, last) {
				return true
			}
		}
		if continuesExpression(source, prev) && TokenText(source, prev) != ";" {
			return true
		}
	}
	tok := tokens[next]
	if tok.Kind == TokDot {
		return true
	}
	if tok.Kind == TokIdent && TokenText(source, tok) == "not" {
		return next+1 < len(tokens) && tokens[next+1].Kind == TokIdent && TokenText(source, tokens[next+1]) == "in"
	}
	if tok.Kind == TokOther {
		switch TokenText(source, tok) {
		// The tokenizer emits these operators one byte at a time.
		case "+", "-", "&":
			return tok.End < len(source) && source[tok.End] == source[tok.Start]
		case "!":
			return tok.End < len(source) && source[tok.End] == '='
		case "~":
			return !bytes.HasPrefix(source[tok.Start:], []byte("~~~"))
		case "^":
			return bytes.HasPrefix(source[tok.Start:], []byte("^^^"))
		case ";":
			return false
		}
	}
	return continuesExpression(source, tok)
}

// ScanQuoteHead finds a quote's `do` or `do:` after its name and options.
// A newline after the options permits a block opener as the next token.
func ScanQuoteHead(source []byte, tokens []Token, from int) int {
	w := NewTokenWalker(source, tokens)
	w.SetPos(from)
	last := TokEOF
	argDepth := 0
	if from < w.N && tokens[from].Kind == TokOpenParen {
		argDepth = 1
	}
	optionDepth := argDepth
	for ; w.More(); w.Advance() {
		kind := w.CurrentKind()
		switch kind {
		case TokDo:
			if w.AtBalancedPoint() {
				return w.Pos()
			}
		case TokOpenBracket:
			// An explicit keyword list can itself be an argument to quote.
			if w.Depth() == argDepth && (w.Pos() == from || last == TokOpenParen || last == TokComma) {
				optionDepth = argDepth + 1
			}
		case TokIdent:
			if w.Depth() == optionDepth && w.BlockDepth() == 0 && w.PeekKind(1) == TokColon && w.CurrentText() == "do" {
				return w.Pos()
			}
		case TokOther:
			if w.AtBalancedPoint() && w.CurrentText() == ";" {
				return -1
			}
		case TokCloseParen, TokCloseBracket, TokCloseBrace, TokCloseAngle:
			if kind == TokCloseBracket && w.Depth() == argDepth+1 {
				optionDepth = argDepth
			}
			if w.Depth() == 0 {
				return -1
			}
		case TokEOL:
			if w.AtBalancedPoint() && last != TokComma {
				if next := NextSigToken(tokens, w.N, w.Pos()+1); next < w.N && tokens[next].Kind == TokDo {
					return next
				}
				return -1
			}
			continue
		case TokComment:
			continue
		case TokEnd, TokEOF:
			if w.AtBalancedPoint() || kind == TokEOF {
				return -1
			}
		}
		last = kind
	}
	return -1
}

// ScanQuoteEnd returns the token after a block or inline quote. As for
// ScanQuoteHead, from is the token after quote. If there is no body the
// caller can resume at from.
func ScanQuoteEnd(source []byte, tokens []Token, from int) int {
	_, end := ScanQuoteBody(source, tokens, from)
	return end
}

// ScanQuoteBody returns the half-open token range of a quote body, including
// a block's closing end. The options preceding do run outside the quote.
func ScanQuoteBody(source []byte, tokens []Token, from int) (start, end int) {
	start, end, _ = ScanQuoteBodyWithOptions(source, tokens, from)
	return start, end
}

// ScanQuoteBodyWithOptions returns the half-open token range of a quote body
// and whether unquote(...) is active inside it. bind_quoted: disables
// unquoting by default, but an explicit unquote: option takes precedence.
func ScanQuoteBodyWithOptions(source []byte, tokens []Token, from int) (start, end int, allowUnquote bool) {
	do := ScanQuoteHead(source, tokens, from)
	if do < 0 {
		return from, from, false
	}
	return scanQuoteBodyAt(source, tokens, from, do)
}

func scanQuoteBodyAt(source []byte, tokens []Token, from, do int) (start, end int, allowUnquote bool) {
	var opts quoteOptions
	opts.scan(source, tokens, from, do)
	if tokens[do].Kind == TokDo {
		return do + 1, ScanBlockEnd(tokens, do), opts.allowUnquote()
	}
	start, end = do+2, inlineQuoteEnd(source, tokens, do)
	// In an inline keyword list, do: need not be the last option. Any
	// trailing quote option runs in the caller's scope outside the quoted AST.
	if end > start {
		body := source[tokens[start].Start:tokens[end-1].End]
		if bytes.IndexByte(body, ':') >= 0 {
			w := NewTokenWalker(source, tokens[:end])
			w.SetPos(start)
			for ; w.More(); w.Advance() {
				if w.CurrentKind() != TokComma || !w.AtBalancedPoint() {
					continue
				}
				key := NextSigToken(tokens, end, w.Pos()+1)
				var optName string
				if key+1 < end && tokens[key].Kind == TokIdent && tokens[key+1].Kind == TokColon {
					optName = TokenText(source, tokens[key])
				} else if key < end && tokens[key].Kind == TokOpenBrace {
					k := NextSigToken(tokens, end, key+1)
					comma := NextSigToken(tokens, end, k+1)
					if comma < end && tokens[k].Kind == TokAtom && tokens[comma].Kind == TokComma {
						optName = TokenText(source, tokens[k])[1:]
					}
				}
				if isQuoteOptionKey(optName) {
					opts.scan(source, tokens, key, end)
					end = w.Pos()
					return start, end, opts.allowUnquote()
				}
			}
		}
	}
	return start, end, opts.allowUnquote()
}

func isQuoteOptionKey(name string) bool {
	switch name {
	case "unquote", "bind_quoted", "location", "context", "generated", "file", "line":
		return true
	}
	return false
}

type quoteOptions struct {
	bindQuoted bool
	unquote    string
}

func (o quoteOptions) allowUnquote() bool {
	return o.unquote == "true" || o.unquote == "" && !o.bindQuoted
}

func (o *quoteOptions) scan(source []byte, tokens []Token, from, limit int) {
	if from >= limit || o.unquote != "" {
		return
	}
	w := NewTokenWalker(source, tokens[:limit])
	w.SetPos(from)
	last := TokEOF
	argDepth := 0
	if tokens[from].Kind == TokOpenParen {
		argDepth = 1
	}
	optionDepth := argDepth
	for ; w.More(); w.Advance() {
		kind := w.CurrentKind()
		switch kind {
		case TokOpenBracket:
			if w.Depth() == argDepth && (w.Pos() == from || last == TokOpenParen || last == TokComma) {
				optionDepth = argDepth + 1
			}
		case TokCloseBracket:
			if w.Depth() == argDepth+1 {
				optionDepth = argDepth
			}
		case TokIdent, TokOpenBrace:
			if w.Depth() != optionDepth || w.BlockDepth() != 0 {
				break
			}
			var key string
			var value int
			if kind == TokIdent && w.PeekKind(1) == TokColon {
				key, value = w.CurrentText(), w.Pos()+2
			} else if kind == TokOpenBrace {
				k := NextSigToken(tokens, limit, w.Pos()+1)
				comma := NextSigToken(tokens, limit, k+1)
				if comma < limit && tokens[k].Kind == TokAtom && tokens[comma].Kind == TokComma {
					key, value = TokenText(source, tokens[k])[1:], comma+1
				}
			}
			switch key {
			case "bind_quoted":
				o.bindQuoted = true
			case "unquote":
				val := NextSigToken(tokens, limit, value)
				for val < limit && tokens[val].Kind == TokOpenParen {
					val = NextSigToken(tokens, limit, val+1)
				}
				if val < limit && tokens[val].Kind == TokIdent {
					switch text := TokenText(source, tokens[val]); text {
					case "true", "false":
						o.unquote = text
						return
					}
				}
			}
		case TokComment, TokEOL:
			continue
		}
		last = kind
	}
}

func inlineQuoteEnd(source []byte, tokens []Token, do int) int {
	return scanDeclarationExpressionEnd(source, tokens, NextSigToken(tokens, len(tokens), do+2))
}

// ScanTypespecEnd returns the first token outside the typespec that starts at
// start. Typespecs commonly span lines inside brackets, after :: or a comma,
// and before a trailing `when`; an ordinary newline at depth zero ends them.
// Keeping this scanner here lets index parsing and open-document lookups use
// exactly the same boundary rules.
func ScanTypespecEnd(source []byte, tokens []Token, n, start int) int {
	depth := 0
	lastSig := start
	for i := start + 1; i < n; i++ {
		tok := tokens[i]
		switch tok.Kind {
		case TokOpenParen, TokOpenBracket, TokOpenBrace, TokOpenAngle:
			depth++
			lastSig = i
		case TokCloseParen, TokCloseBracket, TokCloseBrace, TokCloseAngle:
			if depth > 0 {
				depth--
			}
			lastSig = i
		case TokComment:
			continue
		case TokEOL:
			if depth > 0 {
				continue
			}
			next := NextSigToken(tokens, n, i+1)
			if typespecContinuesAtLineBreak(source, tokens, n, lastSig, next) {
				continue
			}
			return i
		case TokEOF:
			return i
		default:
			if depth == 0 {
				if tok.Kind == TokOther && TokenText(source, tok) == ";" {
					return i
				}
				if i > start+1 && IsStatementBoundaryToken(tok.Kind) {
					return i
				}
			}
			lastSig = i
		}
	}
	return n
}

func typespecContinuesAtLineBreak(source []byte, tokens []Token, n, last, next int) bool {
	if next < n {
		switch tokens[next].Kind {
		case TokWhen:
			return true
		case TokOther:
			// A leading union operator continues `@type t :: A.t()\n | B.t()`.
			if TokenText(source, tokens[next]) == "|" {
				return true
			}
		}
	}
	if last < 0 || last >= n {
		return false
	}
	switch tokens[last].Kind {
	case TokDoubleColon, TokComma, TokWhen, TokRightArrow, TokLeftArrow,
		TokAssoc, TokPipe, TokDot, TokBackslash, TokColon:
		return true
	case TokOther:
		return TokenText(source, tokens[last]) != ";"
	}
	return false
}

// ScanForwardToMacroCallBlockDo reports whether a block-opening `do` follows a
// bare macro call head starting at `from` (the token just after the macro name).
//
// A bare macro call's `do` belongs to the same logical statement, so we
// track bracket depth — a `do` nested inside parens/brackets/braces opens a
// nested construct's block, not the macro's — and we treat an end-of-line at
// bracket depth zero as a statement separator: once one is seen, any token other
// than `do` begins a new statement and the scan stops. This prevents an
// assignment or plain function call (`changeset = build_changeset(...)`) from
// being mistaken for a macro-with-do-block just because a later statement on a
// following line happens to open a `do`.
//
// A line that ends in a comma at bracket depth zero is an exception: a dangling
// comma is never a valid statement terminator in Elixir, so it marks a multi-line
// keyword-argument head (`test "x",\n  async: true do`) and the scan continues.
func ScanForwardToMacroCallBlockDo(tokens []Token, n, from int) (doIdx, nextPos int, hasDo bool) {
	scanDepth := 0
	seenEOLAtZero := false
	lastSigKind := TokEOL
	for k := from; k < n; k++ {
		switch tokens[k].Kind {
		case TokDo:
			if scanDepth == 0 {
				return k, k + 1, true
			}
			lastSigKind = TokDo
		case TokEOL, TokComment:
			// A trailing comma means the head continues on the next line, so this
			// is not a statement boundary. Comments do not reset lastSigKind.
			if scanDepth == 0 && lastSigKind != TokComma {
				seenEOLAtZero = true
			}
		case TokOpenParen, TokOpenBracket, TokOpenBrace:
			scanDepth++
			seenEOLAtZero = false
			lastSigKind = tokens[k].Kind
		case TokCloseParen, TokCloseBracket, TokCloseBrace:
			scanDepth--
			lastSigKind = tokens[k].Kind
		case TokEOF:
			return -1, k, false
		default:
			// At depth 0, after an end-of-line, any non-do token starts a new statement.
			if scanDepth == 0 && seenEOLAtZero {
				return -1, k, false
			}
			lastSigKind = tokens[k].Kind
		}
	}
	return -1, n, false
}

// TrackBlockDepth updates the block depth counter for do/fn/end tokens.
func TrackBlockDepth(kind TokenKind, depth *int) {
	switch kind {
	case TokDo, TokFn:
		*depth += 1
	case TokEnd:
		if *depth > 0 {
			*depth -= 1
		}
	}
}

// AliasShortName returns the alias key for a module path.
func AliasShortName(name string) string {
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		return name[dot+1:]
	}
	return name
}

// ScanKeywordOptionValue scans for `key: Value` immediately after the token at
// from (typically the position after a parsed module expression) and returns the
// Value token text when present. nextPos points one past the Value token.
func ScanKeywordOptionValue(source []byte, tokens []Token, n, from int, key string) (value string, nextPos int, ok bool) {
	nk := NextSigToken(tokens, n, from)
	if nk >= n || tokens[nk].Kind != TokComma {
		return "", from, false
	}
	afterComma := NextSigToken(tokens, n, nk+1)
	if afterComma >= n || tokens[afterComma].Kind != TokIdent || TokenText(source, tokens[afterComma]) != key {
		return "", from, false
	}
	afterKey := NextSigToken(tokens, n, afterComma+1)
	if afterKey >= n || tokens[afterKey].Kind != TokColon {
		return "", from, false
	}
	afterColon := NextSigToken(tokens, n, afterKey+1)
	if afterColon >= n {
		return "", from, false
	}
	if tokens[afterColon].Kind != TokModule && tokens[afterColon].Kind != TokIdent {
		return "", from, false
	}
	return TokenText(source, tokens[afterColon]), afterColon + 1, true
}

// StartsSiblingBranch reports the boundaries that restore the enclosing
// imports without changing block depth. A keyword key (else:) or a
// qualified function (handler.after) is not a block boundary.
func StartsSiblingBranch(source []byte, tokens []Token, i int) bool {
	switch tokens[i].Kind {
	case TokRightArrow:
		return true
	case TokWhen:
		// A guard belongs to the new clause before its arrow. A when
		// in a with generator or a declaration does not open a clause.
		w := NewTokenWalker(source, tokens)
		w.SetPos(i + 1)
		for w.More() {
			if w.AtBalancedPoint() {
				switch w.CurrentKind() {
				case TokRightArrow:
					return true
				case TokLeftArrow, TokDo, TokEnd, TokComma, TokCloseParen:
					return false
				}
			}
			w.Advance()
		}
	case TokIdent:
		switch TokenText(source, tokens[i]) {
		case "else", "after", "rescue", "catch":
			return (i+1 >= len(tokens) || tokens[i+1].Kind != TokColon) && !FollowsDot(tokens, i)
		}
	}
	return false
}

// ImportOptions describes one import. An empty only: list excludes all calls.
type ImportOptions struct {
	Kind string // "only", "except", or ""
	All  string // :macros, :functions or :sigils
	Keys []ImportKey
}

type ImportKey struct {
	Name        string
	Arity, Line int
	Offset      int // byte offset of the name, excluding an atom's leading colon
}

// After returns the effective filter when importing the same module again.
// An except: removes entries from the current selection. A fresh only: or
// unrestricted import starts a new selection. Leave the written keys intact
// for rename and the outer selection intact when leaving a nested block.
func (o ImportOptions) After(previous ImportOptions) ImportOptions {
	if o.Kind != "except" || previous.Kind == "" {
		return o
	}
	if previous.Kind == "only" && previous.All == "" {
		kept := ImportOptions{Kind: "only"}
		for _, key := range previous.Keys {
			if o.Allows(key.Name, key.Arity) {
				kept.Keys = append(kept.Keys, key)
			}
		}
		return kept
	}
	if o.All == "" {
		o.All = previous.All
	}
	if previous.Kind == "except" {
		o.Keys = append(previous.Keys[:len(previous.Keys):len(previous.Keys)], o.Keys...)
	}
	return o
}

// Allows checks an explicit name/arity filter. A caller without the arity
// can still discard names absent from an only: list. A category such as
// :macros needs the definition's kind, which is unavailable while indexing.
func (o ImportOptions) Allows(name string, arity int) bool {
	if o.All == ":sigils" && !strings.HasPrefix(name, "sigil_") {
		return false
	}
	if o.Kind == "" || o.All != "" && o.Kind != "except" {
		return true
	}
	for _, key := range o.Keys {
		if key.Name == name && (arity < 0 || key.Arity < 0 || key.Arity == arity) {
			return o.Kind == "only" || arity < 0
		}
	}
	return o.Kind != "only"
}

// A bare imported call is only a candidate while parsing a
// consumer. Preserve the restriction until the provider is available.
const (
	RefCallUsing     = "via_use" // distinct from a qualified call to the injector
	RefCallImported  = "bare"
	RefCallFunctions = "bare:functions"
	RefCallMacros    = "bare:macros"
)

// ReferenceKind preserves a filter that needs the provider's definition.
func (o ImportOptions) ReferenceKind() string {
	switch o.All {
	case ":functions":
		return RefCallFunctions
	case ":macros":
		return RefCallMacros
	}
	return RefCallImported
}

// ImportFilterForRef recovers the part of a bare call's import filter
// that could not be applied until the provider was indexed.
func ImportFilterForRef(kind string) (ImportOptions, bool) {
	switch kind {
	case RefCallImported:
		return ImportOptions{}, true
	case RefCallFunctions:
		return ImportOptions{All: ":functions"}, true
	case RefCallMacros:
		return ImportOptions{All: ":macros"}, true
	}
	return ImportOptions{}, false
}

// AllowsKind applies the part of the import filter that needs a
// definition. The indexer may not have seen the provider yet.
func (o ImportOptions) AllowsKind(kind string) bool {
	if IsPrivateFunctionKind(kind) {
		return false
	}
	switch o.All {
	case ":functions", ":macros":
		macro := kind == "defmacro" || kind == "defguard"
		return macro == (o.All == ":macros")
	}
	return true
}

// DirectiveArgStart skips a directive and the opening parenthesis of
// its call form. A space before a parenthesis starts a grouped argument.
func DirectiveArgStart(tokens []Token, n, pos int) int {
	j := NextSigToken(tokens, n, pos+1)
	if j < n && tokens[j].Kind == TokOpenParen && tokens[j].Start == tokens[pos].End {
		return NextSigToken(tokens, n, j+1)
	}
	return j
}

// ScanImportOptions reads only: and except: lists, including across lines.
// from is the token after the module name.
func ScanImportOptions(source []byte, tokens []Token, n, from int) (opts ImportOptions) {
	if from >= n || tokens[from].Kind != TokComma {
		return opts
	}
	depth := 0
	list := ""
	lastSig := TokComma
	for i := from + 1; i < n; i++ {
		t := tokens[i]
		switch t.Kind {
		case TokOther:
			if depth == 0 && isSemicolon(source, t) {
				return opts
			}
		case TokEOF, TokDo, TokEnd:
			return opts
		case TokEOL, TokComment:
			// A statement goes on after a comma, a colon, or an open bracket.
			if depth == 0 && lastSig != TokComma && lastSig != TokColon {
				return opts
			}
			continue
		case TokOpenBracket, TokOpenParen, TokOpenBrace:
			depth++
		case TokCloseBracket, TokCloseParen, TokCloseBrace:
			depth--
			if depth < 0 {
				return opts
			}
		case TokAtom:
			if depth == 0 && list == "only" {
				opts.All = TokenText(source, t)
			} else if depth == 2 && (list == "only" || list == "except") {
				if a := TupleKeyArity(source, tokens[:n], i); a >= 0 {
					opts.Keys = append(opts.Keys, ImportKey{Name: strings.TrimPrefix(TokenText(source, t), ":"), Arity: a, Line: t.Line, Offset: t.Start + 1})
				}
			}
		case TokIdent:
			if i+1 < n && tokens[i+1].Kind == TokColon {
				switch name := TokenText(source, t); {
				case depth == 0:
					list = name
					if list == "except" || list == "only" && opts.Kind != "except" {
						opts.Kind = list
					}
				case depth == 1 && (list == "only" || list == "except"):
					opts.Keys = append(opts.Keys, ImportKey{Name: name, Arity: keywordArity(source, tokens, n, i), Line: t.Line, Offset: t.Start})
				}
			}
		}
		lastSig = t.Kind
	}
	return opts
}

// ScanMultiAliasChildren collects child module names from `alias Parent.{A, B}`.
// It expects `from` to point at the token after the parent module expression.
// When stopAtStatement is true, it aborts on statement keywords inside the brace
// body so malformed input does not swallow later declarations.
func ScanMultiAliasChildren(source []byte, tokens []Token, n, from int, stopAtStatement bool) (children []string, nextPos int, ok bool) {
	if from >= n || tokens[from].Kind != TokDot || from+1 >= n || tokens[from+1].Kind != TokOpenBrace {
		return nil, from, false
	}
	k := from + 2
	for k < n && tokens[k].Kind != TokCloseBrace && tokens[k].Kind != TokEOF {
		k = NextSigToken(tokens, n, k)
		if k >= n || tokens[k].Kind == TokCloseBrace {
			break
		}
		if stopAtStatement {
			switch tokens[k].Kind {
			case TokDef, TokDefp, TokDefmacro, TokDefmacrop,
				TokDefmodule, TokEnd, TokImport, TokUse, TokAlias:
				return children, k, true
			}
		}
		child, nk := CollectModuleName(source, tokens, n, k)
		if child != "" {
			children = append(children, child)
		}
		if nk == k {
			k++
		} else {
			k = nk
		}
		if k < n && tokens[k].Kind == TokComma {
			k++
		}
	}
	if k < n && tokens[k].Kind == TokCloseBrace {
		k++
	}
	return children, k, true
}
