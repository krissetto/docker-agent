package supervisor

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuntimeProvenanceAndSpawnRequestConfirmation(t *testing.T) {
	s, scope := ownerTestHost(t, 0, func(context.Context, ViewOwnerIdentity) (ViewOwnerResources, error) {
		return ViewOwnerResources{}, nil
	})
	registered := &ownerTestRuntime{handles: map[string]*ownerTestHandle{}}
	identity := ViewOwnerIdentity{Scope: scope, Source: "startup.yaml", RootSessionID: "root"}
	require.NoError(t, s.RegisterSessionOwner(identity, ownerTestResources(registered, nil), true))

	origin, ok := s.RuntimeProvenance(registered)
	require.True(t, ok)
	assert.Equal(t, identity, origin)
	_, ok = s.RuntimeProvenance(&ownerTestRuntime{})
	assert.False(t, ok, "views without an admitted owner are unconfirmed")

	request := SpawnRequest{Agent: "codex", Origin: origin}
	require.NoError(t, request.Confirm(scope, "startup.yaml"))
	require.ErrorIs(t, request.Confirm(scope, "foreign.yaml"), ErrForeignSpawnOrigin)
	require.ErrorIs(t, request.Confirm(NewViewOwnerScope(), "startup.yaml"), ErrForeignSpawnOrigin)
	require.ErrorIs(t, request.Confirm(nil, "startup.yaml"), ErrForeignSpawnOrigin)
	require.ErrorIs(t, SpawnRequest{Agent: "codex"}.Confirm(scope, ""), ErrForeignSpawnOrigin)

	got, ok := SpawnRequestFrom(WithSpawnRequest(t.Context(), request))
	require.True(t, ok)
	assert.Equal(t, request, got)
	_, ok = SpawnRequestFrom(t.Context())
	assert.False(t, ok)
}
