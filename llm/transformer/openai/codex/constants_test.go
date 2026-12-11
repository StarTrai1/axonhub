package codex

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultModels(t *testing.T) {
	require.Subset(t, DefaultModels(), []string{
		"gpt-5",
		"gpt-5.2-codex",
		"gpt-reserve",
		"gpt-5.6-sol",
		"gpt-5.6-sol-fast",
		"gpt-5.6-terra",
		"gpt-5.6-terra-fast",
		"gpt-5.6-luna",
		"gpt-5.6-luna-fast",
		"gpt-6.3-astra",
		"gpt-6.3-astra-fast",
		"gpt-6.2-astra",
		"gpt-6.2-astra-fast",
		"gpt-6.2-sol",
		"gpt-6.2-sol-fast",
		"gpt-6.1-sol",
		"gpt-6.1-sol-fast",
		"gpt-6-astra",
		"gpt-6-astra-fast",
		"gpt-6-sol",
		"gpt-6-sol-fast",
		"gpt-6-luna",
		"gpt-6-luna-fast",
		"codex-auto-review",
	})
}
