// Package chunkquality holds the types shared by the chunk quality filter:
// verdicts, recorded reasons and settings. It imports nothing from the
// project so the Ent schema, config and the quality phase can all use it.
package chunkquality

// Verdict is the quality outcome of one chunk.
type Verdict string

const (
	// Accepted chunks are embedded and searchable.
	Accepted Verdict = "accepted"
	// Flagged chunks look suspicious but stay embedded and searchable.
	Flagged Verdict = "flagged"
	// Rejected chunks are stored but never embedded or returned by search.
	Rejected Verdict = "rejected"
)

// Reason records one rule a chunk failed: the measured value and the
// threshold it was compared to.
type Reason struct {
	Rule      string  `json:"rule"`
	Verdict   Verdict `json:"verdict"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
}

// Config holds the filter's thresholds. A minimum of 0, a maximum ratio of
// 1 or RepeatMin 0 turns that rule off.
type Config struct {
	Enabled             bool
	MinChars            int
	MinTokens           int
	MinAlphaRatio       float64
	RejectNumericOnly   bool
	NumericOnlyMaxChars int
	RepeatMin           int
	RepeatMaxChars      int
	MaxStopwordRatio    float64
	MaxShortTokenRatio  float64
	MaxMixedTokenRatio  float64
	SoleChunkMinWords   int
}

// DefaultConfig returns the default thresholds.
func DefaultConfig() Config {
	return Config{
		Enabled:             true,
		MinChars:            30,
		MinTokens:           5,
		MinAlphaRatio:       0.30,
		RejectNumericOnly:   true,
		NumericOnlyMaxChars: 50,
		RepeatMin:           3,
		RepeatMaxChars:      200,
		MaxStopwordRatio:    0.60,
		MaxShortTokenRatio:  0.50,
		MaxMixedTokenRatio:  0.30,
		SoleChunkMinWords:   2,
	}
}
