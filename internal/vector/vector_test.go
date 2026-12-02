package vector_test

import (
	"math"
	"testing"

	"github.com/huiyeo/yao-hot/internal/vector"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	orig := []float32{0.5, -1.25, 0.0, 3.1415927}
	blob := vector.EncodeFloat32s(orig)
	if len(blob) != len(orig)*4 {
		t.Fatalf("expected %d bytes, got %d", len(orig)*4, len(blob))
	}
	got, err := vector.DecodeFloat32s(blob)
	if err != nil {
		t.Fatalf("DecodeFloat32s failed: %v", err)
	}
	if len(got) != len(orig) {
		t.Fatalf("expected %d floats, got %d", len(orig), len(got))
	}
	for i := range orig {
		if got[i] != orig[i] {
			t.Fatalf("index %d: want %v, got %v", i, orig[i], got[i])
		}
	}
}

func TestCosineSimilarity(t *testing.T) {
	identical := vector.CosineSimilarity([]float32{1, 2, 3}, []float32{2, 4, 6})
	if math.Abs(identical-1.0) > 1e-6 {
		t.Fatalf("expected identical direction cosine 1.0, got %f", identical)
	}
	orthogonal := vector.CosineSimilarity([]float32{1, 0, 0}, []float32{0, 1, 0})
	if math.Abs(orthogonal) > 1e-6 {
		t.Fatalf("expected orthogonal cosine 0.0, got %f", orthogonal)
	}
	mismatch := vector.CosineSimilarity([]float32{1, 0}, []float32{1, 0, 0})
	if mismatch != 0 {
		t.Fatalf("expected dimension mismatch cosine 0, got %f", mismatch)
	}
}

func TestLexicalSimilarityChineseAndEnglish(t *testing.T) {
	sameEvent := vector.LexicalSimilarity(
		"OpenAI 发布新一代推理模型并开放 API",
		"新模型在数学与编程基准上显著提升，价格下调 40%。",
		"OpenAI 正式推出新一代推理模型 API 降价",
		"该推理模型公布完整编程基准与 API 价格方案。",
	)
	unrelated := vector.LexicalSimilarity(
		"OpenAI 发布新一代推理模型并开放 API",
		"新模型在数学与编程基准上显著提升，价格下调 40%。",
		"巴西咖啡豆产区遭遇干旱导致期货价格上涨",
		"南美气象机构预计今年降雨量低于历史均值。",
	)
	if sameEvent <= 0.25 {
		t.Fatalf("expected high lexical similarity for same event, got %.4f", sameEvent)
	}
	if unrelated >= 0.15 {
		t.Fatalf("expected low lexical similarity for unrelated content, got %.4f", unrelated)
	}
	if sameEvent <= unrelated {
		t.Fatalf("expected sameEvent (%.4f) > unrelated (%.4f)", sameEvent, unrelated)
	}
}
