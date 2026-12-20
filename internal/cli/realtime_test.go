package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func TestNewRealtimeDisabledReusesAuthDB(t *testing.T) {
	auth := domain.RequestDB{}
	rd, closeFn, err := newRealtime(context.Background(), realtime.Settings{}, auth, nil, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, rd)
	require.False(t, rd.Enabled)
	require.NotNil(t, closeFn)
	closeFn()
}
