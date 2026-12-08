package gearbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/steadfast-ly/gearbox-sdk/api"
)

func TestProblemSentinelsMatchTheContract(t *testing.T) {
	var doc any
	if err := yaml.Unmarshal(api.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	want := make(map[string]bool)
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			if raw, ok := n["x-problem-types"]; ok {
				for _, item := range raw.([]any) {
					want[item.(string)] = true
				}
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(doc)

	got := make(map[string]bool)
	for _, sentinel := range problemSentinels {
		got[string(sentinel)] = true
	}
	for name := range want {
		if !got[name] {
			t.Errorf("the contract lists problem type %q with no sentinel", name)
		}
	}
	for name := range got {
		if !want[name] {
			t.Errorf("sentinel %q is not a problem type in the contract", name)
		}
	}
	if len(want) != len(got) {
		t.Fatalf("contract has %d problem types, %d sentinels", len(want), len(got))
	}
}

func TestProblemsMatchSentinels(t *testing.T) {
	problem := &Problem{Type: TypeURI("policy_denied"), Title: "Policy denied", Status: http.StatusForbidden}
	if !errors.Is(problem, ErrPolicyDenied) {
		t.Fatal("a failed Call's problem does not match ErrPolicyDenied")
	}
	if errors.Is(problem, ErrRequestInvalid) {
		t.Fatal("a failed Call's problem matched the wrong sentinel")
	}
	if !errors.Is(problem, &Error{Type: TypeURI("policy_denied")}) {
		t.Fatal("a problem does not match an Error with the same type")
	}

	apiError := &Error{Type: TypeURI("budget_exceeded"), Title: "Budget exceeded", Status: http.StatusTooManyRequests}
	if !errors.Is(apiError, ErrBudgetExceeded) {
		t.Fatal("an Error does not match ErrBudgetExceeded")
	}
	if got := apiError.ProblemType(); got != "budget_exceeded" {
		t.Fatalf("ProblemType() = %q", got)
	}
}

func TestFailedCallIsA200WithANilError(t *testing.T) {
	body := `{"id":"11111111-1111-4111-8111-111111111111","state":"failed","charge":0,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"attempts":[],"error":{"type":"` +
		TypeURI("policy_denied") + `","title":"Policy denied","status":403,"detail":"denied"}}`
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})

	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err != nil {
		t.Fatalf("a failed Call returned an error: %v", err)
	}
	if result.Call.State != CallStateFailed {
		t.Fatalf("state = %q", result.Call.State)
	}
	if !errors.Is(result.Call.Error, ErrPolicyDenied) {
		t.Fatalf("errors.Is(call.Error, ErrPolicyDenied) = false: %v", result.Call.Error)
	}

	runResult, err := client.Run(context.Background(), minimalRequest())
	if err != nil {
		t.Fatalf("Run returned an error for a failed Call: %v", err)
	}
	if !errors.Is(runResult.Call.Error, ErrPolicyDenied) {
		t.Fatal("Run's result lost the failed Call's problem")
	}
}
