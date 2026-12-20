package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaskChangeAudit(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	RegisterResident(&testCommand{name: "job"}, farSpec)
	cfg := &SchedulerConfig{Enable: true, Store: registerTestDB(t), TablePrefix: "audit_", InstanceID: "one"}
	a := startScheduler(t, cfg)
	cfg.InstanceID = "two"
	b := startScheduler(t, cfg)
	ctx := t.Context()
	mux := managementMux(t, b)
	require.NoError(t, a.UpdateTask(WithTaskActor(ctx, "operator"), "job", TaskUpdate{Enabled: boolPtr(false)}))
	managementRequest(t, mux, "POST", "tasks/update", `{"task":"job","timeout":"10s","group":"test"}`, 200)
	managementRequest(t, mux, "POST", "tasks/reset", `{"task":"job"}`, 200)
	managementRequest(t, mux, "POST", "tasks/update", `{"task":"job","spec":"bad"}`, 400)
	list, err := a.TaskChanges(ctx, "job", 0, 0)
	require.NoError(t, err)
	require.Len(t, list, 3)
	require.Equal(t, "reset", list[0].Action)
	require.Equal(t, list[2].Before, list[0].After)
	require.Equal(t, list[1].After, list[0].Before)
	require.Equal(t, list[2].After, list[1].Before)
	require.Equal(t, "10s", list[1].After.Timeout)
	require.Equal(t, "test", list[1].After.Group)
	require.Equal(t, "governor", list[1].Source)
	require.NotEmpty(t, list[1].Peer)
	require.Equal(t, "operator", list[2].Actor)
	require.Equal(t, "one", list[2].InstanceID)
	require.Equal(t, a.sessionID, list[2].SessionID)
	require.False(t, list[2].After.Enabled)
	require.Positive(t, list[2].ChangedAt)
	body := managementRequest(t, mux, "GET", "tasks/changes?task=job&limit=1&before_id=3", "", 200)
	require.Contains(t, body, `"action":"update"`)
	require.NotContains(t, body, "operator")
	managementRequest(t, mux, "GET", "tasks/changes?limit=101", "", 400)
	managementRequest(t, mux, "GET", "tasks/changes?before_id=bad", "", 400)
	managementRequest(t, mux, "POST", "tasks/changes", "", 405)
	store := b.getStore()
	require.NoError(t, store.db.Exec("CREATE TRIGGER skip_change BEFORE INSERT ON audit_worker_task_changes BEGIN SELECT RAISE(IGNORE); END").Error)
	require.ErrorIs(t, b.SetEnabled("job", false), errTaskStore)
	state, err := store.loadTask(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, int8(1), state.Enabled)
	require.True(t, b.Tasks()[0].Enabled)
	require.NoError(t, store.db.Migrator().DropTable(store.changeTable))
	require.ErrorContains(t, store.validateSchema(), "audit_worker_task_changes")
}

func TestMemoryTaskChanges(t *testing.T) {
	resetRegistry(t)
	withNoCommand(t)
	RegisterResident(&testCommand{name: "job"}, farSpec)
	s := startScheduler(t, &SchedulerConfig{Enable: true})
	for i := 0; i < 201; i++ {
		require.NoError(t, s.SetEnabled("job", false))
	}
	list, err := s.TaskChanges(t.Context(), "job", 3, 5)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, uint64(2), list[0].ID)
	require.False(t, list[0].Before.Enabled)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.TaskChanges(ctx, "", 0, 0)
	require.ErrorIs(t, err, context.Canceled)
}
