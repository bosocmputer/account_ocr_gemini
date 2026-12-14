package shopbrain

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

func TestBookingHoldoutFreezesHistoryAtSaveTimeAndExcludesSharedFiles(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	cutoff := day(15)
	newJournal := func(id, group string, created, updated time.Time) Journal {
		return Journal{GuidFixed: id, DocumentRef: group, CreatedAt: created, UpdatedAt: updated, DocDate: day(1)}
	}
	group := func(id, ref, uri string) ImageGroup {
		return ImageGroup{GuidFixed: id, ImageReferences: []rawImageRef{{DocumentImageGUID: ref, ImageURI: uri}}}
	}
	groups := map[string]ImageGroup{
		"invoice":           group("invoice", "shared-image", "https://store.invalid/docs/A.pdf?opaque=first"),
		"same-image":        group("same-image", "shared-image", "https://store.invalid/docs/B.pdf"),
		"same-uri":          group("same-uri", "different-image", "https://STORE.invalid/docs/A.pdf?opaque=second"),
		"case-sensitive":    group("case-sensitive", "case-sensitive-image", "https://store.invalid/docs/a.pdf"),
		"multiple-journals": group("multiple-journals", "many-image", "https://store.invalid/docs/many.png"),
		"two-eras":          group("two-eras", "early-and-late", "https://store.invalid/docs/overlap.png"),
		"repeated-later":    group("repeated-later", "repeated", "https://store.invalid/docs/repeat.png"),
		"repeat-copy":       group("repeat-copy", "repeated", "https://store.invalid/docs/copied.png"),
	}
	journals := []Journal{
		newJournal("clean", "", day(10), day(11)),
		newJournal("same-group", "two-eras", day(10), day(11)),
		newJournal("copy-guid", "same-image", day(10), day(11)),
		newJournal("copy-url", "same-uri", day(10), day(11)),
		newJournal("different-file", "case-sensitive", day(10), day(11)),
		newJournal("edited-too-late", "", day(10), cutoff),
		newJournal("unknown-save-time", "", time.Time{}, day(12)),
		newJournal("held", "invoice", cutoff, day(16)),
		newJournal("shared-with-early", "two-eras", day(16), day(17)),
		newJournal("shared-1", "multiple-journals", day(16), day(17)),
		newJournal("shared-2", "multiple-journals", day(17), day(18)),
		newJournal("duplicate-1", "repeated-later", day(16), day(17)),
		newJournal("duplicate-2", "repeat-copy", day(17), day(18)),
		newJournal("no-image", "missing", day(17), day(18)),
	}
	result := SelectBookingHoldout(journals, groups, cutoff)
	ids := func(items []Journal) []string {
		got := make([]string, 0, len(items))
		for _, j := range items {
			got = append(got, j.GuidFixed)
		}
		return got
	}
	if got := ids(result.History); !reflect.DeepEqual(got, []string{"clean", "different-file"}) {
		t.Fatalf("history contains late work or duplicate image references: %v", got)
	}
	if got := ids(result.Documents); !reflect.DeepEqual(got, []string{"held"}) {
		t.Fatalf("heldout expected one unambiguous dated document: %v", got)
	}
	s := result.Summary
	if s.HistoryRows != 2 || s.ReadyGroups != 1 || s.HistoryDuplicates != 3 || s.LateEdits != 1 || s.MissingSavedAt != 1 ||
		s.AmbiguousGroups != 2 || s.DuplicateGroups != 2 || s.UnavailableSources != 1 || s.FileTypes["pdf"] != 1 {
		t.Fatalf("accounting of excluded and eligible documents is incorrect: %+v", s)
	}
}

func TestBookingHoldoutExcludesReuploadedTaxInvoiceWithDifferentFileIDs(t *testing.T) {
	date := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
	cutoff := date.AddDate(0, 0, 10)
	raw := func(value any) bson.RawValue {
		t.Helper()
		kind, data, err := bson.MarshalValue(value)
		if err != nil {
			t.Fatal(err)
		}
		return bson.RawValue{Type: kind, Value: data}
	}
	journal := func(id, invoice, taxID string, created time.Time) Journal {
		return Journal{GuidFixed: id, DocumentRef: id, CreatedAt: created, DebtAccountType: 1,
			Creditor: &rawParty{Code: taxID, TaxID: taxID},
			Vats:     []rawVat{{VatDocNo: raw(invoice), VatDate: raw(date), CustTaxID: taxID}},
		}
	}
	groups := map[string]ImageGroup{}
	rows := []Journal{
		journal("reuploaded-early", "inv-๑๑", "0105500000001", date),
		journal("other-supplier", "INV-11", "0105500000002", date),
		journal("reuploaded-late", "INV-11", "0105500000001", cutoff),
		journal("duplicate-late-a", "INV-22", "0105500000001", cutoff),
		journal("duplicate-late-b", "INV-22", "0105500000001", cutoff),
	}
	for _, row := range rows {
		groups[row.DocumentRef] = ImageGroup{ImageReferences: []rawImageRef{{DocumentImageGUID: row.GuidFixed, ImageURI: "https://store.invalid/" + row.GuidFixed + ".pdf"}}}
	}
	result := SelectBookingHoldout(rows, groups, cutoff)
	if len(result.History) != 1 || result.History[0].GuidFixed != "other-supplier" ||
		len(result.Documents) != 1 || result.Documents[0].GuidFixed != "reuploaded-late" ||
		result.Summary.HistoryInvoiceDuplicates != 1 || result.Summary.DuplicateInvoiceGroups != 2 {
		t.Fatalf("unexpected invoice overlap: history=%d cases=%d summary=%+v", len(result.History), len(result.Documents), result.Summary)
	}
}

func TestBookingHoldoutTracksEveryInvoiceInAnAmbiguousGroup(t *testing.T) {
	date := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
	cutoff := date.AddDate(0, 0, 10)
	raw := func(value any) bson.RawValue {
		t.Helper()
		kind, data, err := bson.MarshalValue(value)
		if err != nil {
			t.Fatal(err)
		}
		return bson.RawValue{Type: kind, Value: data}
	}
	const supplier = "0105500000001"
	row := func(id, group, number string, savedAt time.Time) Journal {
		return Journal{GuidFixed: id, DocumentRef: group, CreatedAt: savedAt, DebtAccountType: 1,
			Creditor: &rawParty{Code: supplier, TaxID: supplier},
			Vats:     []rawVat{{VatDocNo: raw(number), VatDate: raw(date), CustTaxID: supplier}},
		}
	}
	groups := map[string]ImageGroup{}
	for _, id := range []string{"earlier", "earlier-other", "ambiguous", "copy", "unrelated", "before-copy"} {
		groups[id] = ImageGroup{ImageReferences: []rawImageRef{{DocumentImageGUID: id, ImageURI: "https://store.invalid/" + id + ".pdf"}}}
	}
	history := row("earlier", "earlier", "INV-A", date)
	otherHistory := row("earlier-other", "earlier-other", "INV-B", date)
	beforeCutoff := row("before", "ambiguous", "INV-D", date)
	historicalCopy := row("before-copy", "before-copy", "INV-D", date)
	first := row("first", "ambiguous", "INV-A", cutoff)
	second := row("second", "ambiguous", "INV-B", cutoff)
	copy := row("copy", "copy", "INV-A", cutoff)
	unrelated := row("unrelated", "unrelated", "INV-C", cutoff)
	for _, rows := range [][]Journal{{history, otherHistory, beforeCutoff, historicalCopy, first, second, copy, unrelated}, {history, otherHistory, beforeCutoff, historicalCopy, second, first, copy, unrelated}} {
		got := SelectBookingHoldout(rows, groups, cutoff)
		if len(got.History) != 0 || len(got.Documents) != 1 || got.Documents[0].GuidFixed != "unrelated" ||
			got.Summary.AmbiguousGroups != 1 || got.Summary.DuplicateInvoiceGroups != 1 || got.Summary.HistoryDuplicates != 1 || got.Summary.HistoryInvoiceDuplicates != 3 {
			t.Fatalf("overlap should be independent of journal order: history=%d candidates=%d summary=%+v", len(got.History), len(got.Documents), got.Summary)
		}
	}
}

func TestBookingHoldoutExcludesReuploadedVouchersByOriginalReference(t *testing.T) {
	cutoff := time.Date(2026, 11, 1, 0, 0, 0, 0, holdoutBangkok)
	date := cutoff.AddDate(0, 0, -1)
	groups := map[string]ImageGroup{}
	var rows []Journal
	add := func(id, number, taxID string, original, saved time.Time, sale bool) {
		party := bson.M{"code": "P", "taxid": taxID}
		doc := bson.M{"guidfixed": id, "documentref": id, "createdat": saved, "exdocrefno": number, "exdocrefdate": original, "debtaccounttype": 1, "creditor": party}
		if sale {
			delete(doc, "creditor")
			doc["debtor"] = party
			doc["debtaccounttype"] = 0
		}
		raw, err := bson.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var j Journal
		if err := bson.Unmarshal(raw, &j); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, j)
		groups[id] = ImageGroup{ImageReferences: []rawImageRef{{DocumentImageGUID: id, ImageURI: "https://store.invalid/" + id + ".png"}}}
	}
	const taxID = "0105500000001"
	add("early", " pv-๐๑ ", taxID, date, date, false)
	add("other-party", "PV-01", "0105500000002", date, date, false)
	add("other-day", "PV-01", taxID, date.AddDate(0, 0, -1), date, false)
	add("sale", "PV-01", taxID, date, date, true)
	add("no-date", "PV-01", taxID, time.Time{}, date, false)
	add("placeholder", "PV-01", "0000000000000", date, date, false)
	add("late", "PV-01", taxID, date.Add(time.Hour*20), cutoff, false)
	add("copy-a", "PV-02", taxID, date, cutoff, false)
	add("copy-b", "PV-02", taxID, date, cutoff, false)
	got := SelectBookingHoldout(rows, groups, cutoff)
	if len(got.History) != 5 || got.Summary.HistoryInvoiceDuplicates != 1 || len(got.Documents) != 1 || got.Documents[0].GuidFixed != "late" || got.Summary.DuplicateInvoiceGroups != 2 {
		t.Fatalf("history=%d candidates=%d shared history=%d shared candidates=%d", len(got.History), len(got.Documents), got.Summary.HistoryInvoiceDuplicates, got.Summary.DuplicateInvoiceGroups)
	}
	for _, j := range got.History {
		if j.GuidFixed == "early" {
			t.Fatal("original voucher leaked into history")
		}
	}
	if journalProj["exdocrefno"] != nil {
		t.Fatal("live journal projection includes evaluation-only data")
	}
}
