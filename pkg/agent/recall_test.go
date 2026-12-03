package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecallCapturesPermissionsByValue(t *testing.T) {
	cfg := &Recall{Namespace: "configured", ChatHistoryTool: true}
	opt := WithRecall(cfg)
	cfg.CrossThread = true
	a := New("root", "", opt)
	rc := a.Recall()
	require.NotNil(t, rc)
	require.False(t, rc.CrossThread)
	rc.CrossThread = true
	rc.Namespace = "another-owner"
	require.False(t, a.Recall().CrossThread)
	require.Equal(t, "configured", a.Recall().Namespace)
	require.Nil(t, New("other", "").Recall())
	require.Nil(t, New("other", "", WithRecall(nil)).Recall())
}
