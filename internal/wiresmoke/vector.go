package wiresmoke

import "math"

// syntheticEmbedding builds a deterministic width-N unit-ish vector for seed.
// Distinct seeds give distinct directions, so a query vector equal to a stored one
// is its own nearest neighbour (cosine distance ~0), which is enough to prove
// ORDER BY distance without an embedding endpoint.
//
// It mirrors dp-smoke's `embedding`, which lives in `jennah/subcmds` and cannot be
// imported here: the coverage guard in that package reads this one's registry, so
// an import back would be a cycle. Keep the two in step; a vector that differs
// between the two smokes would make their nearest-neighbour assertions
// incomparable.
func syntheticEmbedding(width, seed int) []float32 {
	v := make([]float32, width)
	for i := range v {
		v[i] = float32(math.Sin(float64(seed)*0.5 + float64(i)*0.01))
	}
	return v
}
