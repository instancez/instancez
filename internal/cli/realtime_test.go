package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/instancez/instancez/internal/domain"
	"github.com/instancez/instancez/internal/realtime"
)

func TestNewRealtimeDisabledOpensNoPool(t *testing.T) {
	rd, closeFn, err := newRealtime(context.Background(), realtime.Settings{}, domain.RequestDB{}, nil, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, rd)
	require.False(t, rd.Enabled)
	require.Nil(t, rd.Engine)
	require.NotNil(t, closeFn)
	closeFn()
}
