package shopbrain

import (
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

type BookingHoldout struct {
	History   []Journal             `json:"-"`
	Documents []Journal             `json:"-"`
	Summary   BookingHoldoutSummary `json:"summary"`
}

type BookingHoldoutSummary struct {
	JournalRows                int            `json:"journal_rows"`
	HistoryRows                int            `json:"history_rows"`
	ReadyGroups                int            `json:"candidate_groups"`
	MissingSavedAt             int            `json:"missing_saved_at"`
	LateEdits                  int            `json:"pre_cutoff_rows_edited_later"`
	HistoryDuplicates          int            `json:"history_rows_sharing_heldout_source"`
	HistoryInvoiceDuplicates   int            `json:"history_rows_sharing_heldout_invoice"`
	HistoryInvoiceIdentified   int            `json:"history_rows_with_invoice_identity"`
	AmbiguousGroups            int            `json:"groups_with_multiple_journals"`
	DuplicateGroups            int            `json:"heldout_groups_sharing_files"`
	DuplicateInvoiceGroups     int            `json:"heldout_groups_sharing_invoice"`
	CandidateInvoiceIdentified int            `json:"candidate_groups_with_invoice_identity"`
	UnavailableSources         int            `json:"late_rows_without_document_source"`
	LaterStatements            int            `json:"late_statement_rows"`
	MultipleFiles              int            `json:"candidate_groups_with_multiple_files"`
	WithVAT                    int            `json:"candidates_with_posted_vat_rows"`
	WithWithholding            int            `json:"candidates_with_posted_withholding_rows"`
	Directions                 map[string]int `json:"posted_party_directions"`
	FileTypes                  map[string]int `json:"file_types_by_group"`
}

type HoldoutDocumentTraits struct {
	Direction, FileType string
	HasVAT, HasWHT      bool
}

func HoldoutTraits(journal Journal, group ImageGroup) HoldoutDocumentTraits {
	direction := billKindForParty(counterparty(journal).Kind)
	if direction == "" {
		direction = "unknown"
	}
	return HoldoutDocumentTraits{direction, holdoutFileType(group), len(journal.Vats) > 0, len(journal.Taxes) > 0}
}

// SelectBookingHoldout freezes visible journal revisions at cutoff. The
// selected documents are candidates for accounting review and OCR evaluation.
func SelectBookingHoldout(journals []Journal, groups map[string]ImageGroup, cutoff time.Time) BookingHoldout {
	result := BookingHoldout{Summary: BookingHoldoutSummary{
		JournalRows: len(journals), Directions: map[string]int{}, FileTypes: map[string]int{},
	}}
	links := make(map[string]int)
	lateGroups := make(map[string]Journal)
	lateIDs := make(map[string]bool)
	for _, journal := range journals {
		if journal.DocumentRef != "" && strings.TrimSpace(journal.BatchID) == "" {
			links[journal.DocumentRef]++
		}
		switch {
		case journal.CreatedAt.IsZero():
			result.Summary.MissingSavedAt++
		case journal.CreatedAt.Before(cutoff):
			// An edit to an earlier journal cannot be reconstructed from its live revision.
		case strings.TrimSpace(journal.BatchID) != "":
			result.Summary.LaterStatements++
		default:
			source, _ := classifySource(journal, groups)
			if source != SourceImage {
				result.Summary.UnavailableSources++
				continue
			}
			lateGroups[journal.DocumentRef] = journal
			lateIDs[journal.GuidFixed] = true
		}
	}

	heldoutRefs := make(map[string]int)
	groupRefs := make(map[string]map[string]struct{}, len(lateGroups))
	heldoutInvoices := make(map[holdoutInvoiceKey]int)
	groupInvoices := make(map[string]map[holdoutInvoiceKey]struct{}, len(lateGroups))
	// A held-out source can contain journals on both sides of the cutoff.
	// Keep every identity for exclusion, even when the group cannot be scored.
	for _, journal := range journals {
		if _, heldOut := lateGroups[journal.DocumentRef]; !heldOut || strings.TrimSpace(journal.BatchID) != "" {
			continue
		}
		invoices := holdoutInvoiceKeys(journal)
		if len(invoices) == 0 {
			continue
		}
		if groupInvoices[journal.DocumentRef] == nil {
			groupInvoices[journal.DocumentRef] = invoices
			continue
		}
		for invoice := range invoices {
			groupInvoices[journal.DocumentRef][invoice] = struct{}{}
		}
	}
	for groupID := range lateGroups {
		refs := holdoutFileKeys(groups[groupID])
		groupRefs[groupID] = refs
		for ref := range refs {
			heldoutRefs[ref]++
		}
		for invoice := range groupInvoices[groupID] {
			heldoutInvoices[invoice]++
		}
	}
	for _, journal := range journals {
		if journal.CreatedAt.IsZero() || !journal.CreatedAt.Before(cutoff) {
			continue
		}
		if !journal.UpdatedAt.IsZero() && !journal.UpdatedAt.Before(cutoff) {
			result.Summary.LateEdits++
			continue
		}
		_, sharesGroup := lateGroups[journal.DocumentRef]
		if sharesGroup || (journal.GuidFixed != "" && lateIDs[journal.GuidFixed]) ||
			hasHoldoutOverlap(holdoutFileKeys(groups[journal.DocumentRef]), heldoutRefs, 1) {
			result.Summary.HistoryDuplicates++
			continue
		}
		invoices := holdoutInvoiceKeys(journal)
		if hasHoldoutOverlap(invoices, heldoutInvoices, 1) {
			result.Summary.HistoryInvoiceDuplicates++
			continue
		}
		if len(invoices) > 0 {
			result.Summary.HistoryInvoiceIdentified++
		}
		result.History = append(result.History, journal)
	}

	for groupID, journal := range lateGroups {
		refs := groupRefs[groupID]
		switch {
		case len(refs) == 0 || journal.GuidFixed == "":
			result.Summary.UnavailableSources++
		case links[groupID] > 1:
			result.Summary.AmbiguousGroups++
		case hasHoldoutOverlap(refs, heldoutRefs, 2):
			result.Summary.DuplicateGroups++
		case hasHoldoutOverlap(groupInvoices[groupID], heldoutInvoices, 2):
			result.Summary.DuplicateInvoiceGroups++
		default:
			result.Documents = append(result.Documents, journal)
			if len(groupInvoices[groupID]) > 0 {
				result.Summary.CandidateInvoiceIdentified++
			}
			group := groups[groupID]
			traits := HoldoutTraits(journal, group)
			result.Summary.FileTypes[traits.FileType]++
			if len(group.ImageReferences) > 1 {
				result.Summary.MultipleFiles++
			}
			result.Summary.Directions[traits.Direction]++
			if traits.HasVAT {
				result.Summary.WithVAT++
			}
			if traits.HasWHT {
				result.Summary.WithWithholding++
			}
		}
	}
	slices.SortFunc(result.Documents, func(a, b Journal) int {
		if when := a.CreatedAt.Compare(b.CreatedAt); when != 0 {
			return when
		}
		return strings.Compare(a.GuidFixed, b.GuidFixed)
	})
	result.Summary.HistoryRows = len(result.History)
	result.Summary.ReadyGroups = len(result.Documents)
	return result
}

func holdoutFileKeys(group ImageGroup) map[string]struct{} {
	keys := make(map[string]struct{})
	for _, ref := range group.ImageReferences {
		if id := strings.TrimSpace(ref.DocumentImageGUID); id != "" {
			keys["guid:"+id] = struct{}{}
		}
		if u, err := url.Parse(strings.TrimSpace(ref.ImageURI)); err == nil && strings.Trim(u.Path, "/") != "" {
			keys["uri:"+strings.ToLower(u.Host)+u.Path] = struct{}{}
		}
	}
	return keys
}

type holdoutInvoiceKey struct {
	direction, taxID, date, number string
}

var holdoutBangkok = time.FixedZone("ICT", 7*60*60)

func holdoutInvoiceKeys(journal Journal) map[holdoutInvoiceKey]struct{} {
	party := counterparty(journal)
	direction := billKindForParty(party.Kind)
	if direction == "" || party.TaxID == "" {
		return nil
	}
	var keys map[holdoutInvoiceKey]struct{}
	add := func(printedNumber string, date time.Time) {
		if date.IsZero() || date.Year() < 1900 || date.Year() > 2199 {
			return
		}
		number := strings.Map(func(r rune) rune {
			if r >= '๐' && r <= '๙' {
				return '0' + r - '๐'
			}
			return r
		}, strings.ToUpper(strings.TrimSpace(printedNumber)))
		if strings.Trim(number, " -–—0") == "" {
			return
		}
		if keys == nil {
			keys = make(map[holdoutInvoiceKey]struct{}, len(journal.Vats)+1)
		}
		keys[holdoutInvoiceKey{direction, party.TaxID, date.In(holdoutBangkok).Format(time.DateOnly), number}] = struct{}{}
	}
	// The same voucher can be uploaded again under a different file ID.
	// Use the original document identity, never a generated journal number.
	if number, ok := journal.OriginalNumber.StringValueOK(); ok {
		add(number, journal.OriginalDate)
	}
	for _, vat := range journal.Vats {
		if validTaxID(vat.CustTaxID) != party.TaxID {
			continue
		}
		date, hasDate := vat.VatDate.TimeOK()
		if number, ok := vat.VatDocNo.StringValueOK(); ok && hasDate {
			add(number, date)
		}
	}
	return keys
}

func hasHoldoutOverlap[T comparable](keys map[T]struct{}, counts map[T]int, threshold int) bool {
	for key := range keys {
		if counts[key] >= threshold {
			return true
		}
	}
	return false
}

func holdoutFileType(group ImageGroup) string {
	var image, pdf, unknown bool
	for _, ref := range group.ImageReferences {
		ext := ""
		if u, err := url.Parse(strings.TrimSpace(ref.ImageURI)); err == nil {
			ext = strings.ToLower(path.Ext(u.Path))
		}
		if ext == "" {
			ext = strings.ToLower(path.Ext(ref.Name))
		}
		switch ext {
		case ".pdf":
			pdf = true
		case ".jpg", ".jpeg", ".png", ".webp":
			image = true
		default:
			unknown = true
		}
	}
	switch {
	case pdf && !image && !unknown:
		return "pdf"
	case image && !pdf && !unknown:
		return "image"
	case pdf || image:
		return "mixed"
	default:
		return "unknown"
	}
}
