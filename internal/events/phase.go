package events

// Phase names one processing step. Values must match the version_processing
// phase enum in internal/ent/schema/version_processing.go.
type Phase string

const (
	PhaseDeduplication Phase = "deduplication"
	PhaseConversion    Phase = "conversion"
	PhaseQuality       Phase = "quality"
	PhaseEmbedding     Phase = "embedding"
	PhaseIndexing      Phase = "indexing"
)

// Phases lists every phase in pipeline order.
var Phases = []Phase{PhaseDeduplication, PhaseConversion, PhaseQuality, PhaseEmbedding, PhaseIndexing}

// Next returns the phase after p, or false when p is the last or unknown.
func (p Phase) Next() (Phase, bool) {
	for i, q := range Phases {
		if q == p && i+1 < len(Phases) {
			return Phases[i+1], true
		}
	}
	return "", false
}

// Message headers set on processing messages.
const (
	// HeaderPhase names the phase a message targets (informational).
	HeaderPhase = "x-archio-phase"
	// HeaderAttempt is the 1-based attempt number for the phase; missing means 1.
	HeaderAttempt = "x-archio-attempt"
)
