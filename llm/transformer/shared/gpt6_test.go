package shared

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGPT63AstraSnapshotScope(t *testing.T) {
	for _, model := range []string{"gpt-6.3-astra", "gpt-6.3-astra-fast", "GPT-6.3-ASTRA-2026-12-11"} {
		require.True(t, IsGPT63Astra(model), model)
	}
	for _, model := range []string{"gpt-6.3-astra-2026-02-30", "gpt-6.3-astra-2026-12-11-fast", "gpt-6.3-astra-ultrafast", "custom/gpt-6.3-astra"} {
		require.False(t, IsGPT63Astra(model), model)
	}
}
