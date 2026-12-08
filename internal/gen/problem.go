package gen

import (
	"fmt"
	"net/http"
	"strings"
)

// ProblemTypeName returns the stable suffix of a problem type URI. The suffix
// is the identifier the contract lists; the base URI is documentation and may
// move.
func ProblemTypeName(uri string) string {
	if i := strings.LastIndexByte(uri, '/'); i >= 0 {
		return uri[i+1:]
	}
	return uri
}

// Error renders the problem as an error.
func (p *Problem) Error() string {
	if p == nil {
		return "<nil>"
	}
	title := p.Title
	if title == "" {
		title = http.StatusText(p.Status)
	}
	detail := ""
	if p.Detail != nil {
		detail = *p.Detail
	}
	if detail != "" {
		return fmt.Sprintf("%d %s: %s", p.Status, title, detail)
	}
	return fmt.Sprintf("%d %s", p.Status, title)
}

// ProblemType returns the stable suffix of the problem's type.
func (p *Problem) ProblemType() string {
	if p == nil {
		return ""
	}
	return ProblemTypeName(p.Type)
}

// Is matches a sentinel or another problem by the type URI's last segment, so
// a failed Call's embedded problem answers errors.Is(call.Error, ErrPolicyDenied).
func (p *Problem) Is(target error) bool {
	if p == nil || p.Type == "" {
		return false
	}
	if t, ok := target.(interface{ ProblemType() string }); ok {
		return ProblemTypeName(p.Type) == t.ProblemType()
	}
	return false
}
