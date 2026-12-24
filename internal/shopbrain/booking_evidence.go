package shopbrain

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	BookingRule      = "shop_rule"
	BookingHistory   = "history"
	BookingConflict  = "conflicting_history"
	BookingNoHistory = "no_history"
	BookingMissing   = "missing_information"
)

// BookingBill carries the observed facts from one document. A nil tax amount
// means the document has not established it, independently of an explicit zero.
type BookingBill struct {
	GroupID, Date, DocumentType, Number, Description, Payment string
	SellerName, SellerTaxID, BuyerName, BuyerTaxID, Currency  string
	TotalSatang                                               int64
	VATSatang, WHTSatang, SubtotalSatang                      *int64
}

type BookingLine struct {
	// Uncertain marks an AI choice that did not clearly fit the billed item.
	Uncertain    bool   `bson:"uncertain,omitempty" json:"uncertain,omitempty"`
	Unpostable   bool   `bson:"unpostable,omitempty" json:"unpostable,omitempty"`
	Code         string `bson:"account_code" json:"account_code"`
	Name         string `bson:"account_name" json:"account_name"`
	Side         string `bson:"side" json:"side"`
	AmountSatang int64  `bson:"amount_satang" json:"amount_satang"`
}

type BookingReference struct {
	ID           string    `bson:"journal_id" json:"journal_id"`
	Number       string    `bson:"number" json:"number"`
	Date         string    `bson:"date" json:"date"`
	DocumentDate string    `bson:"document_date,omitempty" json:"document_date,omitempty"`
	Source       Source    `bson:"source" json:"source"`
	VersionAt    time.Time `bson:"version_at" json:"version_at"`
}

type BookingRuleRef struct {
	ID       string `bson:"id" json:"id"`
	Kind     string `bson:"kind" json:"kind"`
	Revision int64  `bson:"revision" json:"revision"`
}

type BookingOption struct {
	Payment string             `bson:"payment,omitempty" json:"payment,omitempty"`
	Lines   []BookingLine      `bson:"lines" json:"lines"`
	Refs    []BookingReference `bson:"refs" json:"refs"`
}

type BookingAdvice struct {
	Source           string             `bson:"source" json:"source"`
	HistoryStatus    string             `bson:"history_status,omitempty" json:"history_status,omitempty"`
	Direction        string             `bson:"direction,omitempty" json:"direction,omitempty"`
	Date             string             `bson:"date,omitempty" json:"date,omitempty"`
	PartyCode        string             `bson:"party_code,omitempty" json:"party_code,omitempty"`
	DocFormat        string             `bson:"docformat,omitempty" json:"docformat,omitempty"`
	BookCode         string             `bson:"bookcode,omitempty" json:"bookcode,omitempty"`
	Question         string             `bson:"question,omitempty" json:"question,omitempty"`
	Warnings         []string           `bson:"warnings,omitempty" json:"warnings,omitempty"`
	Lines            []BookingLine      `bson:"lines,omitempty" json:"lines,omitempty"`
	Refs             []BookingReference `bson:"refs,omitempty" json:"refs,omitempty"`
	LaterComparisons []BookingReference `bson:"later_comparisons,omitempty" json:"later_comparisons,omitempty"`
	Rules            []BookingRuleRef   `bson:"rules,omitempty" json:"rules,omitempty"`
	Options          []BookingOption    `bson:"options,omitempty" json:"options,omitempty"`
	VAT              *VatInfo           `bson:"vat,omitempty" json:"vat,omitempty"`
	WHT              *WhtInfo           `bson:"wht,omitempty" json:"wht,omitempty"`
	EstimatedVAT     *int64             `bson:"estimated_vat_satang,omitempty" json:"estimated_vat_satang,omitempty"`
	Candidates       []CodeName         `bson:"-" json:"-"`
}

// AdviseBooking finds rules and comparable journal references without
// carrying over the MCP ladder's best-of-several document format fallback.
func (b *Brain) AdviseBooking(bill BookingBill, items []KnowledgeItem) BookingAdvice {
	date, err := parseDay(bill.Date)
	if err != nil {
		return BookingAdvice{Source: BookingMissing, Question: "ขอวันที่บนเอกสารเพื่อเลือกกฎที่มีผล"}
	}
	profile := profileOf(b.Master.Shop, knowledgeAliases(items))
	kind := classifyBill(profile, billParty{bill.SellerName, bill.SellerTaxID}, billParty{bill.BuyerName, bill.BuyerTaxID})
	answer := BookingAdvice{Date: dateText(date), Direction: kind.Direction, DocFormat: b.bookingDocFormat(bill.DocumentType)}
	if kind.Direction == "unknown" {
		answer.Source, answer.Question = BookingMissing, kind.Reason
		return answer
	}
	partyKind := "creditor"
	if kind.Direction == "sale" {
		partyKind = "debtor"
	}
	party := b.resolveParty(mcpSuggestInput{
		PartyName: kind.Counterparty.Name, TaxID: kind.Counterparty.TaxID, PartyKind: partyKind,
	}, new(Suggestion))
	answer.PartyCode = party.code
	basis := knowledgeBill{
		TaxID: party.tax, PartyCode: party.code, PartyKind: partyKind, Description: bill.Description,
		DocFormat: answer.DocFormat, BillType: kind.Direction, Date: answer.Date,
	}
	if rule, overlap := chooseRule(items, basis); rule != nil {
		answer.Source, answer.Rules = BookingRule, []BookingRuleRef{bookingRuleRef(*rule)}
		answer.VAT, answer.WHT = rule.Data.VAT, rule.Data.WHT
		answer.Lines = b.bookingLines(rule.Data, bill)
		if overlap {
			answer.Warnings = append(answer.Warnings, "มีกฎซ้อนกัน")
		}
	} else {
		history := b.comparableHistory(bill, basis, kind.Counterparty.Name, false)
		inclusiveReceipt := kind.Direction == "sale" && bill.VATSatang == nil && abbreviatedTaxInvoice(bill.DocumentType)
		if inclusiveReceipt && len(history) == 0 && kind.Counterparty.Name == "" && kind.Counterparty.TaxID == "" {
			history = b.abbreviatedTaxHistory(bill, answer.Date)
		}
		// Offices key old bills out of order, so the same party's entries dated
		// after this bill still show how the shop books it.
		later := false
		if len(history) == 0 {
			history = b.comparableHistory(bill, basis, kind.Counterparty.Name, true)
			later = len(history) > 0
		}
		b.applyBookingHistory(&answer, bill, history)
		if later {
			answer.Warnings = append(answer.Warnings, "อ้างอิงจากรายการที่ลงวันที่หลังบิลใบนี้")
		} else {
			answer.LaterComparisons = b.laterBookingComparisons(bill, basis, kind.Counterparty.Name)
		}
		if answer.Source == BookingNoHistory {
			answer.HistoryStatus = b.bookingHistoryStatus(bill, basis, kind.Counterparty.Name)
		}
		if inclusiveReceipt && answer.Source == BookingNoHistory {
			answer.Source = BookingMissing
			answer.Question = "ใบกำกับภาษีอย่างย่อรวม VAT ไว้ในราคา กรุณาตรวจอัตราภาษีและแยกยอดขายกับภาษีขาย"
		}
	}
	if len(answer.Lines) > 0 {
		b.remapBooking(&answer, items)
	}
	return answer
}

func (b *Brain) bookingDocFormat(label string) string {
	label = normalizeName(label)
	if label == "" {
		return ""
	}
	match := ""
	for _, format := range b.Master.Templates {
		if normalizeName(format.DocCode) != label && normalizeName(format.Description) != label {
			continue
		}
		if match != "" && match != format.DocCode {
			return ""
		}
		match = format.DocCode
	}
	return match
}

type bookingHistory struct {
	entries []entry
}

// AbbreviatedTaxInvoice reports a tax invoice that cannot support input VAT.
func AbbreviatedTaxInvoice(label string) bool { return abbreviatedTaxInvoice(label) }

func abbreviatedTaxInvoice(label string) bool {
	label = normalizeName(label)
	return strings.Contains(label, "ใบกำกับภาษีอย่างย่อ") || strings.Contains(label, "ใบกำกับภาษีย่อ")
}

func (b *Brain) abbreviatedTaxHistory(bill BookingBill, date string) []bookingHistory {
	payment := paymentKind(bill.Payment)
	if payment == "outstanding" || strings.Contains(bill.Payment, "โอน") || strings.Contains(bill.Payment, "บัตร") {
		return nil
	}
	var history bookingHistory
	seen := make(map[string]bool)
	for i := len(b.entries) - 1; i >= 0; i-- {
		e := b.entries[i]
		description := strings.TrimSpace(e.j.AccountDescription)
		if e.j.GuidFixed == "" || seen[e.j.GuidFixed] || e.j.DocumentRef == "" || e.j.DocumentRef == bill.GroupID || e.src == SourceStatement ||
			bookingExampleDate(e.j) == "" || bookingExampleDate(e.j) > date || !completeBookingExample(e.j) || e.party.Kind != "debtor" ||
			(description != "อย่างย่อ" && !abbreviatedTaxInvoice(description)) {
			continue
		}
		// The single debit must represent the cash sale. Another pattern is a
		// reason to ask for confirmation, even when the chart has a cash code.
		cash := len(e.lines) == 3 && b.hasSingleCashDebit(e)
		if _, account := b.inclusiveHistoryVAT([]entry{e}, bill); !cash || account == "" {
			return nil
		}
		if len(history.entries) > 0 && e.shape.fullKey() != history.entries[0].shape.fullKey() {
			return nil
		}
		seen[e.j.GuidFixed] = true
		history.entries = append(history.entries, e)
	}
	if len(history.entries) < 2 {
		return nil
	}
	return []bookingHistory{history}
}

func (b *Brain) hasSingleCashDebit(e entry) bool {
	debit := ""
	for _, line := range e.lines {
		if line.side == "D" {
			if debit != "" {
				return false
			}
			debit = line.code
		}
	}
	return strings.Contains(normalizeName(b.chart[debit].Name), normalizeName("เงินสดในมือ"))
}

func (b *Brain) inclusiveHistoryVAT(entries []entry, bill BookingBill) (*int64, string) {
	if bill.TotalSatang <= 0 || bill.SubtotalSatang != nil || (bill.WHTSatang != nil && *bill.WHTSatang != 0) {
		return nil, ""
	}
	rate := 0.0
	account := ""
	for _, e := range entries {
		if len(e.j.Vats) != 1 || len(e.j.Taxes) != 0 || e.shape.VAT == nil || e.shape.WHT != nil {
			return nil, ""
		}
		row := e.j.Vats[0]
		if !(row.VatRate > 0 && row.VatRate <= 100) || row.ExceptVat != 0 || row.VatAmount <= 0 ||
			(rate != 0 && rate != row.VatRate) {
			return nil, ""
		}
		gross := satang(e.total)
		expected := int64(math.Round(float64(gross) * row.VatRate / (100 + row.VatRate)))
		if diff := satang(row.VatAmount) - expected; gross <= 0 || diff < -1 || diff > 1 {
			return nil, ""
		}
		var match string
		for _, line := range e.lines {
			name := normalizeName(b.chart[line.code].Name)
			diff := satang(line.amount) - satang(row.VatAmount)
			if line.side == "C" && strings.Contains(name, normalizeName("ภาษีขาย")) && diff >= -1 && diff <= 1 {
				if match != "" {
					return nil, ""
				}
				match = line.code
			}
		}
		if match == "" || (account != "" && account != match) {
			return nil, ""
		}
		account = match
		rate = row.VatRate
	}
	amount := int64(math.Round(float64(bill.TotalSatang) * rate / (100 + rate)))
	if amount <= 0 || amount >= bill.TotalSatang {
		return nil, ""
	}
	return &amount, account
}

func bookingExampleDate(j Journal) string {
	if j.DocumentRef != "" && !j.OriginalDate.IsZero() && j.OriginalDate.Year() >= 1900 && j.OriginalDate.Year() <= 2199 {
		return dateText(j.OriginalDate)
	}
	if j.DocDate.IsZero() {
		return ""
	}
	return dateText(j.DocDate)
}

func completeBookingExample(j Journal) bool {
	var debit, credit int64
	for _, line := range j.Details {
		if math.IsNaN(line.Debit) || math.IsNaN(line.Credit) || math.IsInf(line.Debit, 0) || math.IsInf(line.Credit, 0) {
			return false
		}
		d, c := satang(line.Debit), satang(line.Credit)
		if d == 0 && c == 0 {
			continue
		}
		if strings.TrimSpace(line.AccountCode) == "" || d < 0 || c < 0 || d > 0 && c > 0 {
			return false
		}
		debit, credit = debit+d, credit+c
	}
	return debit > 0 && credit > 0 && debit == credit
}

func bookingHistoryScore(e entry, bill BookingBill, traits knowledgeBill, partyName, payment, description string) int {
	if e.j.GuidFixed == "" || e.src == SourceStatement || bill.GroupID != "" && e.j.DocumentRef == bill.GroupID {
		return 0
	}
	facts := knowledgeBillForEntry(e)
	kind := paymentKind(facts.Description)
	if facts.BillType != "" && facts.BillType != traits.BillType || payment != "" && kind != "" && payment != kind ||
		traits.DocFormat != "" && facts.DocFormat != "" && facts.DocFormat != traits.DocFormat {
		return 0
	}
	matchParty := traits.TaxID != "" && traits.TaxID == facts.TaxID ||
		traits.PartyCode != "" && traits.PartyCode == facts.PartyCode && facts.PartyKind == traits.PartyKind ||
		partyName != "" && facts.PartyKind == traits.PartyKind && normalizeName(e.party.Name) == normalizeName(partyName)
	matchItems := description != "" && description == bookingDescription(facts.Description)
	matchingFormat := traits.DocFormat != "" && traits.DocFormat == facts.DocFormat
	if !matchParty && (!matchItems || facts.BillType == "" && !matchingFormat) {
		return 0
	}
	score := 0
	if matchParty {
		score += 4
	}
	if matchItems {
		score += 2
	}
	if payment != "" && payment == kind {
		score++
	}
	return score
}

func (b *Brain) bookingHistoryStatus(bill BookingBill, traits knowledgeBill, partyName string) string {
	payment, description := paymentKind(bill.Payment), bookingDescription(bill.Description)
	for _, e := range b.incompleteBooking {
		if date := bookingExampleDate(e.j); date != "" && date <= traits.Date &&
			bookingHistoryScore(e, bill, traits, partyName, payment, description) > 0 {
			return "incomplete_example"
		}
	}
	return "no_matching_example"
}

func (b *Brain) comparableHistory(bill BookingBill, traits knowledgeBill, partyName string, later bool) []bookingHistory {
	payment := paymentKind(bill.Payment)
	description := bookingDescription(bill.Description)
	byShape := map[string]int{}
	best, ways := 0, []bookingHistory{}
	seen := map[string]bool{}
	for i := len(b.entries) - 1; i >= 0; i-- {
		e := b.entries[i]
		if seen[e.j.GuidFixed] || bookingExampleDate(e.j) == "" || (bookingExampleDate(e.j) > traits.Date) != later {
			continue
		}
		score := bookingHistoryScore(e, bill, traits, partyName, payment, description)
		// An entry dated after the bill needs the same party, not just similar items.
		if score == 0 || later && score < 4 || score < best || !completeBookingExample(e.j) {
			continue
		}
		if score > best {
			best, ways, byShape = score, nil, map[string]int{}
		}
		seen[e.j.GuidFixed] = true
		key := b.sameCashKey(e)
		index, ok := byShape[key]
		if !ok {
			index = len(ways)
			byShape[key] = index
			ways = append(ways, bookingHistory{})
		}
		ways[index].entries = append(ways[index].entries, e)
	}
	for _, way := range ways {
		preferUsualCash(way.entries)
	}
	return ways
}

// sameCashKey groups bookings that differ only in which cash-in-hand code was
// picked. Duplicate codes with the same name are not two ways to book a bill.
func (b *Brain) sameCashKey(e entry) string {
	keys := make([]string, 0, len(e.lines))
	cash := false
	for _, line := range e.lines {
		code := line.code
		if name := normalizeName(b.chart[code].Name); name == normalizeName("เงินสดในมือ") {
			code, cash = "cash:"+name, true
		}
		keys = append(keys, code+line.side)
	}
	if !cash {
		return e.shape.fullKey()
	}
	sort.Strings(keys)
	return strings.Join(slices.Compact(keys), "+") + "|" + vatKey(e.shape.VAT) + "|" + whtKey(e.shape.WHT)
}

// preferUsualCash moves the most frequent exact booking first; ties keep the
// newest one, which is the order entries arrive in.
func preferUsualCash(entries []entry) {
	counts := map[string]int{}
	for _, e := range entries {
		counts[e.shape.fullKey()]++
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return counts[entries[i].shape.fullKey()] > counts[entries[j].shape.fullKey()]
	})
}

func (b *Brain) laterBookingComparisons(bill BookingBill, traits knowledgeBill, partyName string) []BookingReference {
	payment, description := paymentKind(bill.Payment), bookingDescription(bill.Description)
	var matches []entry
	for _, e := range b.entries {
		date := bookingExampleDate(e.j)
		if date == "" || date <= traits.Date {
			continue
		}
		// Item and payment matches without a matching counterparty score at most three.
		score := bookingHistoryScore(e, bill, traits, partyName, payment, description)
		sameAmount := bill.TotalSatang > 0 && satang(e.total) == bill.TotalSatang
		sameFormat := traits.DocFormat != "" && traits.DocFormat == e.j.DocFormat
		if score >= 4 && (sameAmount || sameFormat || score >= 6) && completeBookingExample(e.j) {
			matches = append(matches, e)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		a, b := bookingExampleDate(matches[i].j), bookingExampleDate(matches[j].j)
		if a != b {
			return a < b
		}
		return matches[i].j.GuidFixed < matches[j].j.GuidFixed
	})
	return bookingReferences(matches)
}

func (b *Brain) applyBookingHistory(answer *BookingAdvice, bill BookingBill, ways []bookingHistory) {
	switch len(ways) {
	case 0:
		answer.Source = BookingNoHistory
		answer.Candidates = BookingChartCandidates(b.Master.Accounts, bill, answer.Direction)
	case 1:
		entries := ways[0].entries
		answer.Source, answer.Refs = BookingHistory, bookingReferences(entries)
		answer.VAT, answer.WHT = entries[0].shape.VAT, entries[0].shape.WHT
		answer.DocFormat, answer.BookCode = b.historyDocumentCodes(entries)
		rule := historyRule(entries)
		if answer.Direction == "sale" && bill.VATSatang == nil && abbreviatedTaxInvoice(bill.DocumentType) && len(entries) >= 2 {
			if estimated, account := b.inclusiveHistoryVAT(entries, bill); estimated != nil {
				for i := range rule.Lines {
					if rule.Lines[i].AccountCode == account && rule.Lines[i].Side == "C" {
						rule.Lines[i].Basis = "vat"
					} else if rule.Lines[i].Basis == "vat" {
						rule.Lines[i].Basis = ""
					}
				}
				bill.VATSatang = estimated
				answer.EstimatedVAT = estimated
				answer.Warnings = append(answer.Warnings, "ยอดรวมมี VAT คำนวณภาษีขายจากอัตราในรายการอ้างอิง กรุณาตรวจยอดก่อนบันทึก")
			}
		}
		answer.Lines = b.bookingLines(rule, bill)
	default:
		answer.Source = BookingConflict
		answer.Question = "รายการอ้างอิงลงบัญชีหลายแบบ กรุณายืนยันวิธีชำระหรือเลือกตัวอย่างที่ตรงกับเอกสาร"
		for _, way := range ways[:min(len(ways), 5)] {
			answer.Options = append(answer.Options, BookingOption{
				Payment: paymentKind(way.entries[0].j.AccountDescription),
				Lines:   b.bookingLines(historyRule(way.entries), bill), Refs: bookingReferences(way.entries),
			})
		}
	}
}

func bookingReferences(entries []entry) []BookingReference {
	refs := make([]BookingReference, 0, min(5, len(entries)))
	for _, e := range entries[:min(5, len(entries))] {
		version := journalVersionAt(e.j.UpdatedAt, e.j.CreatedAt, e.j.DocDate)
		refs = append(refs, BookingReference{
			ID: e.j.GuidFixed, Number: e.j.DocNo, Date: dateText(e.j.DocDate), DocumentDate: bookingExampleDate(e.j), Source: e.src, VersionAt: version,
		})
	}
	return refs
}

func bookingRuleRef(item KnowledgeItem) BookingRuleRef {
	return BookingRuleRef{ID: item.ID, Kind: item.Kind, Revision: item.Revision}
}

func (b *Brain) historyDocumentCodes(entries []entry) (format, book string) {
	format, book = entries[0].j.DocFormat, entries[0].j.BookCode
	for _, e := range entries[1:] {
		if e.j.DocFormat != format {
			format = ""
		}
		if e.j.BookCode != book {
			book = ""
		}
	}
	for _, v := range b.Master.JournalBooks {
		if v.Code == book {
			return format, book
		}
	}
	return format, ""
}

func historyRule(entries []entry) KnowledgeData {
	v := entries[0].shape
	data := KnowledgeData{VAT: v.VAT, WHT: v.WHT}
	vat, wht := historyTaxAccount(entries[0], "vat"), historyTaxAccount(entries[0], "wht")
	for _, e := range entries[1:] {
		if vat != "" && vat != historyTaxAccount(e, "vat") {
			vat = ""
		}
		if wht != "" && wht != historyTaxAccount(e, "wht") {
			wht = ""
		}
	}
	for _, line := range entries[0].lines {
		l := KnowledgeLine{AccountCode: line.code, Side: line.side}
		if key := line.code + line.side; key == vat && key != wht {
			l.Basis = "vat"
		} else if key == wht && key != vat {
			l.Basis = "wht"
		}
		data.Lines = append(data.Lines, l)
	}
	return data
}

func historyTaxAccount(e entry, tax string) string {
	var amount int64
	if tax == "vat" {
		for _, row := range e.j.Vats {
			amount += satang(row.VatAmount)
		}
	} else {
		for _, row := range e.j.Taxes {
			amount += row.withholdingSatang()
		}
	}
	if amount <= 0 {
		return ""
	}
	key := ""
	for _, line := range e.lines {
		if satang(line.amount) == amount {
			if key != "" {
				return ""
			}
			key = line.code + line.side
		}
	}
	return key
}

func (b *Brain) bookingLines(rule KnowledgeData, bill BookingBill) []BookingLine {
	lines := make([]BookingLine, 0, len(rule.Lines))
	knownVAT, knownWHT := false, false
	handed, weighted := map[string]int{}, map[string]int{}
	for _, l := range rule.Lines {
		if l.Side != "D" && l.Side != "C" {
			return nil
		}
		lines = append(lines, BookingLine{Code: l.AccountCode, Name: b.chart[l.AccountCode].Name, Side: l.Side})
		knownVAT = knownVAT || l.Basis == "vat"
		knownWHT = knownWHT || l.Basis == "wht"
		if l.Basis != "vat" && l.Basis != "wht" {
			handed[l.Side]++
			if l.Weight > 0 {
				weighted[l.Side]++
			}
		}
	}
	vat, wht := bill.VATSatang, bill.WHTSatang
	if bill.TotalSatang <= 0 || (vat == nil && (knownVAT || rule.VAT != nil)) || (wht == nil && (knownWHT || rule.WHT != nil)) ||
		(vat != nil && *vat > 0 && !knownVAT) || (wht != nil && *wht > 0 && !knownWHT) ||
		(handed["D"] > 1 && weighted["D"] != handed["D"]) ||
		(handed["C"] > 1 && weighted["C"] != handed["C"]) {
		return lines
	}
	in := mcpSuggestInput{TotalAmount: baht(bill.TotalSatang)}
	if vat != nil {
		in.VatAmount = baht(*vat)
	}
	if wht != nil {
		in.WhtAmount = baht(*wht)
	}
	priced, _ := b.priceRule(rule, in)
	for i, line := range priced.Lines {
		lines[i].AmountSatang = satang(line.Amount)
	}
	return lines
}

func (b *Brain) remapBooking(advice *BookingAdvice, items []KnowledgeItem) {
	remaps := remapsFor(items, advice.Date)
	applied := map[string]bool{}
	for i, line := range advice.Lines {
		remap := remaps[line.Code]
		if remap == nil {
			continue
		}
		to := remap.Data.ToAccount
		advice.Lines[i].Code, advice.Lines[i].Name = to, b.chart[to].Name
		if !applied[remap.ID] {
			advice.Rules = append(advice.Rules, bookingRuleRef(*remap))
			applied[remap.ID] = true
		}
	}
}

func paymentKind(text string) string {
	text = strings.ToLower(text)
	for _, match := range []string{"ค้างชำระ", "ยังไม่ชำระ", "ยังไม่ได้ชำระ", "ชำระภายใน", "unpaid", "credit term"} {
		if strings.Contains(text, match) {
			return "outstanding"
		}
	}
	for _, match := range []string{"ชำระแล้ว", "จ่ายแล้ว", "รับเงินแล้ว", "paid in full", "payment received"} {
		if strings.Contains(text, match) {
			return "paid"
		}
	}
	return ""
}

var bookingPaymentTerms = strings.NewReplacer("ค้างชำระ", "", "ชำระแล้ว", "", "จ่ายแล้ว", "", "รับเงินแล้ว", "")

func bookingDescription(text string) string {
	return normalizeDescription(bookingPaymentTerms.Replace(text))
}

// BookingChartCandidates limits fallback proposals to relevant posting accounts.
func BookingChartCandidates(accounts []Account, bill BookingBill, direction string) []CodeName {
	const (
		candidateLimit = 30
		operatingLimit = 10
	)
	description := normalizeDescription(bill.Description)
	type candidate struct {
		CodeName
		score     int
		operating bool
	}
	rows := make([]candidate, 0, len(accounts))
	for _, a := range accounts {
		if !a.AllowsPosting() || strings.TrimSpace(a.Code) == "" || strings.TrimSpace(a.Name) == "" {
			continue
		}
		name, score := normalizeDescription(a.Name), 0
		if name != "" && strings.Contains(description, name) {
			score += 4
		}
		for _, anchor := range []string{"เงินสด", "เงินฝาก", "เจ้าหนี้", "ลูกหนี้", "ภาษี", "หัก ณ ที่จ่าย"} {
			if strings.Contains(a.Name, anchor) {
				score += 2
				break
			}
		}
		if direction == "sale" && strings.Contains(a.Name, "รายได้") || direction == "purchase" && strings.Contains(a.Name, "ค่า") {
			score++
		}
		// Goods are booked to purchase or sales accounts, whose names rarely say "ค่า".
		if direction == "purchase" && a.Category == 5 && strings.HasPrefix(name, "ซื้อ") ||
			direction == "sale" && a.Category == 4 && (strings.HasPrefix(name, "ขาย") || strings.HasPrefix(name, "รายได้")) {
			score += 2
		}
		if strings.Contains(name, "เงินสดในมือ") ||
			direction == "purchase" && strings.Contains(name, "เจ้าหนี้การค้า") ||
			direction == "sale" && strings.Contains(name, "ลูกหนี้การค้า") {
			score++
		}
		if bill.WHTSatang != nil && *bill.WHTSatang > 0 && strings.Contains(name, "หัก ณ ที่จ่าย") &&
			(direction == "purchase" && a.Category == 2 || direction == "sale" && a.Category == 1) {
			score += 3
		}
		if bill.VATSatang != nil && *bill.VATSatang > 0 &&
			(direction == "purchase" && a.Category == 1 && strings.Contains(name, "ภาษีซื้อ") ||
				direction == "sale" && a.Category == 2 && strings.Contains(name, "ภาษีขาย")) {
			score += 3
		}
		operating := (direction == "purchase" && a.Category == 5 || direction == "sale" && a.Category == 4) &&
			!strings.Contains(name, "ภาษี")
		// Bill descriptions can name the item or service while the chart uses a broader expense name.
		if operating && direction == "purchase" &&
			((strings.Contains(description, "กระดาษ") || strings.Contains(description, "วัสดุสำนักงาน") || strings.Contains(description, "อุปกรณ์สำนักงาน")) &&
				(strings.Contains(name, "วัสดุสิ้นเปลืองสำนักงาน") || strings.Contains(name, "วัสดุสำนักงาน") || strings.Contains(name, "เครื่องเขียน")) ||
				strings.Contains(description, "ค่าบริการ") &&
					(strings.Contains(name, "ค่าบริการอื่น") || strings.Contains(name, "ค่าบริการทั่วไป"))) {
			score += 3
		}
		rows = append(rows, candidate{CodeName: CodeName{Code: a.Code, Name: a.Name, Category: a.Category}, score: score, operating: operating})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].score > rows[j].score })
	out := make([]CodeName, 0, min(candidateLimit, len(rows)))
	selected := make(map[string]bool, cap(out))
	// Reserve room for revenue or expenses when a chart has many tax and settlement accounts.
	for _, a := range rows {
		if a.operating && !selected[a.Code] {
			out = append(out, a.CodeName)
			selected[a.Code] = true
			if len(out) == operatingLimit {
				break
			}
		}
	}
	for _, a := range rows {
		if len(out) == candidateLimit {
			break
		}
		if selected[a.Code] {
			continue
		}
		out = append(out, a.CodeName)
		selected[a.Code] = true
	}
	return out
}
