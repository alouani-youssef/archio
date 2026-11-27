package worker

import (
	"testing"

	"archio/internal/events"
)

func TestDefaultPhasesCoverAllPhases(t *testing.T) {
	phases := defaultPhases(nil, nil, nil)
	for _, p := range events.Phases {
		if phases[p] == nil {
			t.Errorf("no implementation for phase %q", p)
		}
	}
}
