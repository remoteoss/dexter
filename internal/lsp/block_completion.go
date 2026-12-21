package lsp

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/remoteoss/dexter/internal/parser"
	"go.lsp.dev/protocol"
)

func (s *Server) OnTypeFormatting(ctx context.Context, params *protocol.DocumentOnTypeFormattingParams) ([]protocol.TextEdit, error) {
	pos := params.Position
	ext := filepath.Ext(uriToPath(params.TextDocument.URI))
	if params.Ch != "\n" || pos.Line == 0 || (ext != ".ex" && ext != ".exs") {
		return nil, nil
	}
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.Get(docURI)
	if !ok {
		return nil, nil
	}

	var previous string
	remaining := text
	for range pos.Line {
		previous, remaining, ok = strings.Cut(remaining, "\n")
		if !ok {
			return nil, nil
		}
	}
	line, _, _ := strings.Cut(remaining, "\n")
	line = strings.TrimSuffix(line, "\r")
	if strings.Trim(line, " \t") != "" || int(pos.Character) != len(line) {
		return nil, nil
	}
	// Avoid tokenizing on ordinary newlines.
	if !strings.Contains(previous, "do") && !strings.Contains(previous, "->") {
		return nil, nil
	}

	row := int(pos.Line)
	tokens, source, ok := s.docs.GetTokens(docURI)
	if !ok || !bytes.Equal(source, []byte(text)) || ctx.Err() != nil {
		return nil, nil
	}
	eol := sort.Search(len(tokens), func(i int) bool { return tokens[i].Line >= row+1 }) - 1
	if eol < 1 || tokens[eol].Line != row || tokens[eol].Kind != parser.TokEOL {
		return nil, nil
	}

	header := eol - 1
	if tokens[header].Kind == parser.TokComment {
		header--
	}
	if header < 0 || tokens[header].Line != row {
		return nil, nil
	}
	opener := header
	switch tokens[header].Kind {
	case parser.TokDo:
	case parser.TokRightArrow:
		opener = anonymousFunctionOpener(source, tokens, header)
		if opener < 0 {
			return nil, nil
		}
	default:
		return nil, nil
	}

	indent := leadingBlockIndent(source, tokens[opener])
	next := parser.NextSigToken(tokens, len(tokens), eol+1)
	// Existing indented content may belong to the block being edited.
	if next < len(tokens) && tokens[next].Kind != parser.TokEOF &&
		len(leadingBlockIndent(source, tokens[next])) > len(indent) {
		return nil, nil
	}

	// An outdented end may close a surrounding block, but indentation alone
	// is ambiguous while the opener is being edited.
	walker := parser.NewTokenWalker(source, tokens)
	walker.SetPos(opener)
	for ; walker.More(); walker.Advance() {
		tok := walker.Current()
		if tok.Kind == parser.TokEnd && walker.BlockDepth() == 1 {
			prefix := source[bytes.LastIndexByte(source[:tok.Start], '\n')+1 : tok.Start]
			if len(bytes.Trim(prefix, " \t")) > 0 || len(prefix) >= len(indent) ||
				!endClosesOuterBlock(source, tokens, opener, walker.Pos(), prefix) {
				return nil, nil
			}
			break
		}
	}

	newline := "\n"
	if tokens[eol].Start > 0 && source[tokens[eol].Start-1] == '\r' {
		newline = "\r\n"
	}
	editPos := s.outPosLine(line, row, len(line))
	return []protocol.TextEdit{{
		Range:   protocol.Range{Start: editPos, End: editPos},
		NewText: newline + string(indent) + "end",
	}}, nil
}

// endClosesOuterBlock uses indentation only when the token stream is missing
// a closer and the existing end lines up with an enclosing block. If there
// are enough ends to close all open blocks, keep that lexical pairing.
func endClosesOuterBlock(source []byte, tokens []parser.Token, opener, closer int, indent []byte) bool {
	walker := parser.NewTokenWalker(source, tokens)
	var enclosing []parser.Token
	for ; walker.Pos() < opener; walker.Advance() {
		switch walker.CurrentKind() {
		case parser.TokDo, parser.TokFn:
			enclosing = append(enclosing, walker.Current())
		case parser.TokEnd:
			if len(enclosing) > 0 {
				enclosing = enclosing[:len(enclosing)-1]
			}
		}
	}
	if !slices.ContainsFunc(enclosing, func(tok parser.Token) bool {
		return bytes.Equal(leadingBlockIndent(source, tok), indent)
	}) {
		return false
	}
	walker.AdvanceWithDepthTracking(closer + 1)
	for walker.More() && walker.BlockDepth() > 0 {
		walker.Advance()
	}
	return walker.BlockDepth() > 0
}

// anonymousFunctionOpener finds the fn for its first clause's arrow. An arrow
// in a case or in a subsequent fn clause does not introduce another block.
func anonymousFunctionOpener(source []byte, tokens []parser.Token, arrow int) int {
	type block struct {
		opener, bracketDepth int
		hasArrow             bool
	}
	var blocks []block
	walker := parser.NewTokenWalker(source, tokens)
	for ; walker.Pos() <= arrow; walker.Advance() {
		switch walker.CurrentKind() {
		case parser.TokDo, parser.TokFn:
			blocks = append(blocks, block{opener: walker.Pos(), bracketDepth: walker.Depth()})
		case parser.TokEnd:
			if len(blocks) > 0 {
				blocks = blocks[:len(blocks)-1]
			}
		case parser.TokRightArrow:
			if len(blocks) == 0 {
				continue
			}
			top := &blocks[len(blocks)-1]
			if tokens[top.opener].Kind != parser.TokFn || top.hasArrow || walker.Depth() != top.bracketDepth {
				continue
			}
			if walker.Pos() == arrow {
				return top.opener
			}
			top.hasArrow = true
		}
	}
	return -1
}

func leadingBlockIndent(source []byte, token parser.Token) []byte {
	start := bytes.LastIndexByte(source[:token.Start], '\n') + 1
	prefix := source[start:token.Start]
	return prefix[:len(prefix)-len(bytes.TrimLeft(prefix, " \t"))]
}
