package web

import "testing"

func TestAccountHealthModelDenials(t *testing.T) {
	h := newAccountHealth()
	h.MarkModelNotEntitled("acc1", "Gpt_6_Reasoning")
	if !h.IsModelDenied("acc1", "gpt_6_reasoning") {
		t.Fatal("expected case-insensitive denial")
	}
	if h.IsModelDenied("acc2", "gpt_6_reasoning") {
		t.Fatal("denial should be scoped per account")
	}
	h.ClearModelNotEntitled("acc1", "GPT_6_REASONING")
	if h.IsModelDenied("acc1", "Gpt_6_Reasoning") {
		t.Fatal("expected denial to be cleared")
	}
	h.MarkModelNotEntitled("acc1", "Claude_Opus")
	h.MarkModelNotEntitled("acc1", "Gpt_63_Astra_Reasoning")
	h.ClearAccountModelDenials("acc1")
	if h.IsModelDenied("acc1", "Claude_Opus") || h.IsModelDenied("acc1", "Gpt_63_Astra_Reasoning") {
		t.Fatal("expected all denials for acc1 to be cleared")
	}
}
