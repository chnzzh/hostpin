package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/chnzzh/hostpin/internal/config"
	"github.com/chnzzh/hostpin/internal/core"
	"github.com/chnzzh/hostpin/internal/model"
	"github.com/chnzzh/hostpin/internal/store"
	"github.com/chnzzh/hostpin/internal/store/sqlstore"
	"github.com/google/uuid"
)

type slowDeleteStore struct {
	store.Store
	deleteStarted chan struct{}
	unblockDelete chan struct{}
}

func (s *slowDeleteStore) DeleteNode(ctx context.Context, id string) error {
	close(s.deleteStarted)
	select {
	case <-s.unblockDelete:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Store.DeleteNode(ctx, id)
}

func TestHandleAdminDeleteNodeDetachedSurvivesRequestCancel(t *testing.T) {
	ctx := context.Background()
	repository, err := sqlstore.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "detached-delete.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()

	now := time.Now().UTC()
	admin := store.Admin{ID: uuid.NewString(), Username: "admin", PasswordHash: "hash", CreatedAt: now, UpdatedAt: now}
	if err := repository.Initialize(ctx, admin, "pin123", model.DefaultSiteSettings()); err != nil {
		t.Fatal(err)
	}
	enrolled, err := repository.EnrollNode(ctx, store.EnrollParams{
		Request: model.EnrollmentRequest{
			InstallID: uuid.NewString(),
			Token:     "hpa_slowdel.secret",
			Role:      model.NodeRoleMonitor,
			Metadata:  model.EnrollmentMetadata{Name: "SlowDeleteNode"},
			Config:    model.DefaultAgentConfig(),
		},
		NodeID: uuid.NewString(), TokenID: "slowdel", TokenHash: "hash", Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SaveProbeTask(ctx, model.ProbeTask{
		Name: "SlowDeleteNode", Type: model.ProbeICMP, IPVersion: 4, Target: "198.51.100.10",
		IntervalSeconds: 30, TimeoutSeconds: 2, Purpose: model.ProbePurposeLatency,
		RunOn: model.NodeRoleProbe, TargetNodeID: enrolled.Node.ID, Public: true, Samples: 3, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	slowStore := &slowDeleteStore{
		Store:         repository,
		deleteStarted: make(chan struct{}),
		unblockDelete: make(chan struct{}),
	}
	api := &API{
		cfg:            config.Default(),
		store:          slowStore,
		hub:            core.NewHub(),
		traffic:        core.NewTrafficTracker(),
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		agentStreams:   make(map[string]map[chan struct{}]struct{}),
		deleteSyncWait: 15 * time.Millisecond,
		deletingNodes:  make(map[string]chan struct{}),
		deletingTasks:  make(map[int64]chan struct{}),
		shutdown:       make(chan struct{}),
	}
	defer api.Shutdown()

	revoked, unregister := api.registerAgentStream(enrolled.Node.ID)
	defer unregister()

	baseReq := requestWithNodeAndAdmin(t, http.MethodDelete, enrolled.Node.ID, "", admin)
	reqCtx, cancelReq := context.WithCancel(baseReq.Context())
	deleteReq := baseReq.WithContext(reqCtx)
	deleteRes := httptest.NewRecorder()
	api.handleAdminDeleteNode(deleteRes, deleteReq)
	// Simulate client/Cloudflare closing the HTTP connection immediately after timeout/return.
	cancelReq()

	if deleteRes.Code != http.StatusNoContent {
		t.Fatalf("handleAdminDeleteNode status = %d, want 204", deleteRes.Code)
	}
	select {
	case <-revoked:
	default:
		t.Fatal("active agent stream was not revoked immediately")
	}
	select {
	case <-slowStore.deleteStarted:
	case <-time.After(time.Second):
		t.Fatal("background DeleteNode did not start")
	}

	// While background cleanup is still running, admin and public inventories must already exclude the node and its latency targets.
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/nodes", nil)
	listRes := httptest.NewRecorder()
	api.handleAdminNodes(listRes, listReq)
	var listPayload struct {
		Data []model.Node `json:"data"`
	}
	if err := json.Unmarshal(listRes.Body.Bytes(), &listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Data) != 0 {
		t.Fatalf("deleting node remained visible in handleAdminNodes: %#v", listPayload.Data)
	}

	overview, err := api.latencyOverview(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.Targets) != 0 {
		t.Fatalf("deleting node's latency targets remained visible: %#v", overview.Targets)
	}

	// Allow background cleanup to finish and verify physical deletion succeeds despite canceled request context.
	close(slowStore.unblockDelete)
	if err := api.waitPendingDeletes(ctx); err != nil {
		t.Fatalf("waitPendingDeletes: %v", err)
	}
	if _, err := repository.GetNode(ctx, enrolled.Node.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetNode after background delete = %v, want ErrNotFound", err)
	}
}
