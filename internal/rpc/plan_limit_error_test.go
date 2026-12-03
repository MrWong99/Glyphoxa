package rpc_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// assertPlanLimit checks a refusal carries the Plan Limit reason and key.
func assertPlanLimit(t *testing.T, err error, key limits.Resource) {
	t.Helper()
	var ce *connect.Error
	if !asConnect(err, &ce) || ce.Code() != connect.CodeResourceExhausted {
		t.Fatalf("err = %v, want ResourceExhausted", err)
	}
	if got := ce.Meta().Get("Glyphoxa-Error-Reason"); got != "plan_limit_reached" {
		t.Errorf("reason = %q", got)
	}
	if got := ce.Meta().Get("Glyphoxa-Limit"); got != string(key) {
		t.Errorf("limit = %q, want %s", got, key)
	}
}

func asConnect(err error, out **connect.Error) bool {
	ce, ok := err.(*connect.Error)
	if ok {
		*out = ce
	}
	return ok
}

func TestCreateMap_BlobQuotaIsPlanLimitReached(t *testing.T) {
	t.Parallel()
	store := newFakeMapStore()
	blobs := newMemBlobs()
	blobs.putErr = &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 100, Used: 90}
	client, _ := mapClient(t, store, blobs)
	_, err := client.CreateMap(context.Background(), connect.NewRequest(createReq("Saltmarsh")))
	assertPlanLimit(t, err, limits.MaxBlobBytes)
	if len(store.created) != 0 {
		t.Fatal("row created after the blob was refused")
	}
}

func TestSetNodePortrait_BlobQuotaIsPlanLimitReached(t *testing.T) {
	t.Parallel()
	node := portraitNode()
	store := &fakePortraitStore{node: node}
	blobs := newMemBlobs()
	blobs.putErr = &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 100, Used: 90}
	client := portraitClient(t, store, blobs, nil)
	_, err := client.SetNodePortrait(context.Background(),
		connect.NewRequest(&managementv1.SetNodePortraitRequest{
			NodeId: node.ID.String(), ImageBytes: []byte{9}, ContentType: "image/png",
		}))
	assertPlanLimit(t, err, limits.MaxBlobBytes)
}
