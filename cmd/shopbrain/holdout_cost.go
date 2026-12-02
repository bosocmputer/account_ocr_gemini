package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
)

type holdoutGeminiRates struct {
	Input       float64 `json:"input"`
	CachedInput float64 `json:"cached_input"`
	Output      float64 `json:"output_including_thinking"`
}

type holdoutGeminiCost struct {
	Rates               holdoutGeminiRates `json:"usd_per_million_tokens"`
	Complete            bool               `json:"complete"`
	CallsWithUsage      int                `json:"calls_with_usage"`
	OCRUSD              float64            `json:"ocr_known_usd"`
	ProposalUSD         float64            `json:"proposal_known_usd"`
	KnownTotalUSD       float64            `json:"known_total_usd"`
	USDPerVerifiedDraft *float64           `json:"usd_per_verified_draft,omitempty"`
}

func parseHoldoutGeminiRates(value string) (holdoutGeminiRates, error) {
	parts := strings.Split(value, ",")
	var rates holdoutGeminiRates
	fields := []*float64{&rates.Input, &rates.CachedInput, &rates.Output}
	invalid := fmt.Errorf("Gemini rates must be three nonnegative USD amounts: input,cached input,output")
	if len(parts) != len(fields) {
		return rates, invalid
	}
	for i, field := range fields {
		amount, err := strconv.ParseFloat(strings.TrimSpace(parts[i]), 64)
		if err != nil || amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
			return rates, invalid
		}
		*field = amount
	}
	return rates, nil
}

func (r holdoutResult) estimateGeminiCost(rates holdoutGeminiRates) holdoutGeminiCost {
	cost := holdoutGeminiCost{Rates: rates}
	usage := r.Metrics.GeminiUsage
	if usage == nil {
		return cost
	}
	var validOCR, validProposal bool
	cost.OCRUSD, validOCR = rates.estimate(usage.OCR)
	cost.ProposalUSD, validProposal = rates.estimate(usage.Proposal)
	if total := cost.OCRUSD + cost.ProposalUSD; !math.IsInf(total, 0) {
		cost.KnownTotalUSD = total
	} else {
		return holdoutGeminiCost{Rates: rates}
	}
	cost.CallsWithUsage = usage.OCR.CallsWithUsage + usage.Proposal.CallsWithUsage
	cost.Complete = validOCR && validProposal && cost.CallsWithUsage > 0 && r.Coverage != nil && r.Coverage.UsageMissingDocuments == 0
	if cost.Complete && r.Metrics.VerifiedReadyDrafts > 0 {
		unit := cost.KnownTotalUSD / float64(r.Metrics.VerifiedReadyDrafts)
		cost.USDPerVerifiedDraft = &unit
	}
	return cost
}

func (r holdoutGeminiRates) estimate(op booking.HoldoutGeminiOperation) (float64, bool) {
	if op.Calls < 0 || op.CallsWithUsage < 0 || op.CallsWithUsage > op.Calls || op.InputTokens < 0 || op.CachedInputTokens < 0 ||
		op.CachedInputTokens > op.InputTokens || op.OutputTokens < 0 || op.TotalTokens < op.InputTokens || op.TotalTokens-op.InputTokens < op.OutputTokens {
		return 0, false
	}
	// Booking GenerateContent has no tools, so total minus prompt is the
	// generated output including thinking, even in captures with older SDKs.
	output := op.TotalTokens - op.InputTokens
	cost := float64(op.InputTokens-op.CachedInputTokens)/1e6*r.Input + float64(op.CachedInputTokens)/1e6*r.CachedInput + float64(output)/1e6*r.Output
	if math.IsInf(cost, 0) {
		return 0, false
	}
	return cost, op.Calls == op.CallsWithUsage && (op.Calls == 0 || op.TotalTokens > 0)
}
