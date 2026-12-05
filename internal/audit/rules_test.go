package audit

import (
	"testing"

	"github.com/huponx/gocommon/auditclient"
	workspacev1 "github.com/huponx/protogen/go/workspace/v1"
)

func TestRulesAreValid(t *testing.T) {
	if err := auditclient.Validate(Rules, workspacev1.File_workspace_v1_workspace_proto); err != nil {
		t.Fatal(err)
	}
}
