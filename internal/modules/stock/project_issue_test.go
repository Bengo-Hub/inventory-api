package stock

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A project_issue is refused before any database work when it has no project or does not take
// stock out.
func TestProjectIssueValidation(t *testing.T) {
	s := &Service{}
	pid := uuid.New()
	cases := []struct {
		name string
		req  AdjustStockRequest
		want string
	}{
		{"no project", AdjustStockRequest{SKU: "X", Adjustment: -2, Reason: "project_issue"}, "needs project_id"},
		{"nil project", AdjustStockRequest{SKU: "X", Adjustment: -2, Reason: "project_issue", ProjectID: &uuid.Nil}, "needs project_id"},
		{"adds stock", AdjustStockRequest{SKU: "X", Adjustment: 3, Reason: "project_issue", ProjectID: &pid}, "must be negative"},
	}
	for _, c := range cases {
		_, err := s.AdjustStock(context.Background(), uuid.New(), c.req)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}
