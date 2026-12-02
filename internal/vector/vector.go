package vector

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"unicode"
)

// EncodeFloat32s serializes a float32 embedding slice into compact little-endian IEEE 754 bytes.
func EncodeFloat32s(v []float32) []byte {
	if len(v) == 0 {
		return nil
	}
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

// DecodeFloat32s deserializes little-endian IEEE 754 bytes back into a float32 slice.
func DecodeFloat32s(b []byte) ([]float32, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if len(b)%4 != 0 {
		return nil, errors.New("invalid float32 vector byte length")
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out, nil
}

// CosineSimilarity computes cosine similarity between two equal-dimension vectors in [-1, 1].
// Returns 0 for empty, zero-norm, or dimension-mismatched inputs.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa := float64(a[i])
		fb := float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

// RunningMean updates an existing mean vector with one additional vector of the same dimension.
func RunningMean(existing []float32, existingCount int, added []float32) []float32 {
	if len(added) == 0 {
		return existing
	}
	if len(existing) != len(added) || existingCount <= 0 {
		out := make([]float32, len(added))
		copy(out, added)
		return out
	}
	out := make([]float32, len(added))
	total := float64(existingCount + 1)
	weight := float64(existingCount)
	for i := range added {
		out[i] = float32((float64(existing[i])*weight + float64(added[i])) / total)
	}
	return out
}

// AverageVectors computes the element-wise arithmetic mean of equal-length non-empty vectors.
func AverageVectors(vecs [][]float32) []float32 {
	var dim int
	var sum []float64
	count := 0
	for _, v := range vecs {
		if len(v) == 0 {
			continue
		}
		if dim == 0 {
			dim = len(v)
			sum = make([]float64, dim)
		} else if len(v) != dim {
			continue
		}
		for i, f := range v {
			sum[i] += float64(f)
		}
		count++
	}
	if count == 0 {
		return nil
	}
	out := make([]float32, dim)
	inv := 1.0 / float64(count)
	for i := range sum {
		out[i] = float32(sum[i] * inv)
	}
	return out
}

// LexicalSimilarity computes a [0, 1] title/summary lexical overlap score for fallback recall
// when embeddings are unconfigured or unavailable. It combines ASCII word tokens and CJK bigrams.
func LexicalSimilarity(titleA, summaryA, titleB, summaryB string) float64 {
	titleTokensA := tokenizeForOverlap(titleA, 200)
	titleTokensB := tokenizeForOverlap(titleB, 200)
	fullTokensA := tokenizeForOverlap(titleA+" "+summaryA, 500)
	fullTokensB := tokenizeForOverlap(titleB+" "+summaryB, 500)

	titleDice := diceSimilarity(titleTokensA, titleTokensB)
	fullDice := diceSimilarity(fullTokensA, fullTokensB)
	if len(titleTokensA) == 0 || len(titleTokensB) == 0 {
		return fullDice
	}
	return 0.65*titleDice + 0.35*fullDice
}

func diceSimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	overlap := 0
	for tok := range a {
		if _, ok := b[tok]; ok {
			overlap++
		}
	}
	return float64(2*overlap) / float64(len(a)+len(b))
}

func tokenizeForOverlap(text string, maxRunes int) map[string]struct{} {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if maxRunes > 0 && len(runes) > maxRunes {
		runes = runes[:maxRunes]
	}

	tokens := make(map[string]struct{}, 64)
	var asciiBuf strings.Builder
	var cjkRun []rune

	flushASCII := func() {
		if asciiBuf.Len() >= 2 {
			tokens[asciiBuf.String()] = struct{}{}
		}
		asciiBuf.Reset()
	}
	flushCJK := func() {
		if len(cjkRun) == 1 {
			tokens[string(cjkRun)] = struct{}{}
		} else if len(cjkRun) >= 2 {
			for i := 0; i < len(cjkRun)-1; i++ {
				tokens[string(cjkRun[i:i+2])] = struct{}{}
			}
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range runes {
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			cjkRun = append(cjkRun, r)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			flushCJK()
			asciiBuf.WriteRune(r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return tokens
}
