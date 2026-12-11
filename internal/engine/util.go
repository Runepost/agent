package engine

import (
	"encoding/json"

	"github.com/runepost/agent/internal/flow"
	"github.com/runepost/agent/internal/source"
)

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

type (
	sourceT = source.Source
	flowT   = *flow.Flow
)
