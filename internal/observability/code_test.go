package observability

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kinorai/omnifeed/internal/domain"
)

// Every FailureKind has an explicit row in codeFor: a new kind must be mapped
// (and documented in docs/errors.md) deliberately, not inherit the default.
// The kinds are read from the domain source, so a new constant cannot be
// left out of this list.
func TestClassify_EveryKindMapped(t *testing.T) {
	kinds := failureKinds(t)
	if len(kinds) < 10 {
		t.Fatalf("found %d FailureKind constants in domain/errors.go, want them all", len(kinds))
	}
	doc, err := os.ReadFile("../../docs/errors.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range kinds {
		if _, ok := codeFor[k]; !ok {
			t.Errorf("FailureKind %q has no error code", k)
		}
		if !strings.Contains(string(doc), "| `"+string(k)+"` |") {
			t.Errorf("FailureKind %q is not in docs/errors.md's mapping table", k)
		}
	}
}

// failureKinds returns the value of every FailureKind constant declared in
// internal/domain/errors.go.
func failureKinds(t *testing.T) []domain.FailureKind {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "../domain/errors.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []domain.FailureKind
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			vs := s.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "FailureKind" {
				continue
			}
			for _, v := range vs.Values {
				if lit, ok := v.(*ast.BasicLit); ok {
					kinds = append(kinds, domain.FailureKind(strings.Trim(lit.Value, `"`)))
				}
			}
		}
	}
	return kinds
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want Failure
	}{
		{"nil", nil, Failure{}},
		{"429 with retry-after", &domain.FetchError{Kind: domain.KindHTTP429, StatusCode: 429, RetryAfter: 1500 * time.Millisecond},
			Failure{Code: CodeRateLimited, Retryable: true, RetryAfter: 1500 * time.Millisecond, UpstreamStatus: 429}},
		{"captcha", &domain.FetchError{Kind: domain.KindCaptcha, StatusCode: 403}, Failure{Code: CodeCaptcha, UpstreamStatus: 403}},
		{"bare deadline", context.DeadlineExceeded, Failure{Code: CodeTimeout, Retryable: true}},
		{"plain error", errors.New("boom"), Failure{Code: CodeUpstreamError}},
		{"dns blocked", &domain.FetchError{Kind: domain.KindDNSBlocked}, Failure{Code: CodeDNSBlocked}},
		{"invalid request wins over kind", fmt.Errorf("url rejected: %w", &domain.InvalidRequestError{Err: errors.New("empty hostname")}),
			Failure{Code: CodeInvalidRequest}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got != tc.want {
				t.Errorf("Classify() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFailureFields(t *testing.T) {
	f := Failure{Code: CodeRateLimited, Retryable: true, RetryAfter: 1500 * time.Millisecond, UpstreamStatus: 429}
	got := f.Fields()
	if got["code"] != "rate_limited" || got["retryable"] != true || got["retry_after_s"] != 2 || got["upstream_status"] != 429 {
		t.Errorf("Fields() = %v", got)
	}
	bare := Failure{Code: CodeBlocked}.Fields()
	if _, has := bare["retry_after_s"]; has {
		t.Errorf("unknown retry-after must be omitted: %v", bare)
	}
	if _, has := bare["upstream_status"]; has {
		t.Errorf("unknown status must be omitted: %v", bare)
	}
}
