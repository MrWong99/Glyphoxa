package rpc

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
)

// TestNoLiteralCodeInternalOutsideInternalErr enforces #830: every CodeInternal
// error returned by internal/rpc must go through internalErr() so server-side
// structured logging and wire redaction ("internal error") stay uniform.
func TestNoLiteralCodeInternalOutsideInternalErr(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/rpc dir: %v", err)
	}

	fset := token.NewFileSet()
	foundHelper := false

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		connectAliases := map[string]bool{}
		dotImport := false
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil || path != "connectrpc.com/connect" {
				continue
			}
			switch {
			case imp.Name == nil:
				connectAliases["connect"] = true
			case imp.Name.Name == ".":
				dotImport = true
			case imp.Name.Name != "_":
				connectAliases[imp.Name.Name] = true
			}
		}

		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && name == "internal_error.go" && fn.Recv == nil && fn.Name.Name == "internalErr" {
				foundHelper = true
				continue
			}

			ast.Inspect(decl, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.SelectorExpr:
					if node.Sel.Name != "CodeInternal" {
						return true
					}
					if id, ok := node.X.(*ast.Ident); ok && connectAliases[id.Name] {
						pos := fset.Position(node.Pos())
						t.Errorf("%s:%d: literal %s.CodeInternal outside internalErr(); use internalErr(log, msg, err, kv...) instead",
							pos.Filename, pos.Line, id.Name)
					}
				case *ast.Ident:
					if dotImport && node.Name == "CodeInternal" {
						pos := fset.Position(node.Pos())
						t.Errorf("%s:%d: literal CodeInternal outside internalErr(); use internalErr(log, msg, err, kv...) instead",
							pos.Filename, pos.Line)
					}
				}
				return true
			})
		}
	}

	if !foundHelper {
		t.Fatal("internal_error.go: func internalErr not found")
	}
}

func TestInternalErr_RedactsWireAndLogsDetails(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	secretErr := errors.New("pq: relation secret_table does not exist")
	kv := make([]any, 2, 6)
	kv[0], kv[1] = "campaign_id", "c-123"
	sentinel := kv[:4]
	sentinel[2], sentinel[3] = "keep_k", "keep_v"

	ce := internalErr(log, "ListItems: store read failed", secretErr, kv...)
	if ce.Code() != connect.CodeInternal {
		t.Fatalf("code = %v, want CodeInternal", ce.Code())
	}
	if ce.Message() != "internal error" {
		t.Fatalf("message = %q, want %q", ce.Message(), "internal error")
	}
	if strings.Contains(ce.Error(), "secret_table") {
		t.Errorf("wire error leaked underlying detail: %q", ce.Error())
	}

	logged := buf.String()
	for _, want := range []string{"ListItems: store read failed", "campaign_id=c-123", "secret_table"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log output %q missing %q", logged, want)
		}
	}
	// Caller's kv backing array past len(kv) must not be mutated.
	if sentinel[2] != "keep_k" || sentinel[3] != "keep_v" {
		t.Errorf("internalErr mutated caller kv backing array: %v", sentinel)
	}
}

func TestInternalErr_NilErrAndNilLogger(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	ce := internalErr(log, "catalog mismatch", nil, "tool", "dice")
	if ce.Code() != connect.CodeInternal || ce.Message() != "internal error" {
		t.Fatalf("got (%v, %q), want (CodeInternal, internal error)", ce.Code(), ce.Message())
	}
	logged := buf.String()
	if !strings.Contains(logged, "catalog mismatch") || !strings.Contains(logged, "tool=dice") {
		t.Errorf("log output %q missing expected fields", logged)
	}
	if strings.Contains(logged, "err=") {
		t.Errorf("log output %q should omit err= when err is nil", logged)
	}

	// Nil logger falls back to slog.Default() without panicking.
	ceNil := internalErr(nil, "nil logger fallback", errors.New("boom"))
	if ceNil.Code() != connect.CodeInternal || ceNil.Message() != "internal error" {
		t.Fatalf("nil logger: got (%v, %q), want (CodeInternal, internal error)", ceNil.Code(), ceNil.Message())
	}
}
