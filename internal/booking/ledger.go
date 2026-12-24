package booking

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// LedgerJournal is the accounting projection of a journal. It is used for
// comparing a save intent with the posted record, not for writing the ledger.
type LedgerJournal struct {
	ID              string       `bson:"guidfixed" json:"-"`
	Cancelled       bool         `bson:"iscancel,omitempty" json:"-"`
	CreatedAt       time.Time    `bson:"createdat" json:"-"`
	UpdatedAt       time.Time    `bson:"updatedat" json:"-"`
	DocNo           string       `bson:"docno" json:"docno"`
	DocumentRef     string       `bson:"documentref" json:"documentref"`
	ExternalRef     string       `bson:"exdocrefno" json:"exdocrefno,omitempty"`
	ExternalRefDate *time.Time   `bson:"exdocrefdate,omitempty" json:"exdocrefdate,omitempty"`
	DocDate         time.Time    `bson:"docdate" json:"docdate"`
	BookCode        string       `bson:"bookcode" json:"bookcode"`
	BranchCode      string       `bson:"branchcode" json:"branchcode"`
	DocFormat       string       `bson:"docformat" json:"docformat"`
	PartyType       int          `bson:"debtaccounttype" json:"debtaccounttype"`
	Debtor          LedgerParty  `bson:"debtor" json:"debtor"`
	Creditor        LedgerParty  `bson:"creditor" json:"creditor"`
	Lines           []LedgerLine `bson:"journaldetail" json:"journaldetail"`
	VAT             []LedgerVAT  `bson:"vats" json:"vats"`
	WHT             []LedgerWHT  `bson:"taxes" json:"taxes"`
}

type LedgerParty struct {
	CustomerType int    `bson:"customertype" json:"customertype,omitempty"`
	BranchNumber string `bson:"branchnumber" json:"branchnumber,omitempty"`
	Code         string `bson:"code" json:"code"`
}

type LedgerLine struct {
	Code   string  `bson:"accountcode" json:"accountcode"`
	Debit  float64 `bson:"debitamount" json:"debitamount"`
	Credit float64 `bson:"creditamount" json:"creditamount"`
}

type LedgerVAT struct {
	Organization int       `bson:"organization" json:"organization,omitempty"`
	Number       string    `bson:"vatdocno" json:"vatdocno"`
	Date         time.Time `bson:"vatdate" json:"vatdate"`
	Type         int       `bson:"vattype" json:"vattype"`
	Mode         int       `bson:"vatmode" json:"vatmode"`
	Period       int       `bson:"vatperiod" json:"vatperiod"`
	Year         int       `bson:"vatyear" json:"vatyear"`
	Base         float64   `bson:"vatbase" json:"vatbase"`
	Rate         float64   `bson:"vatrate" json:"vatrate"`
	Amount       float64   `bson:"vatamount" json:"vatamount"`
	Exempt       float64   `bson:"exceptvat" json:"exceptvat"`
	TaxID        string    `bson:"custtaxid" json:"custtaxid"`
	BranchCode   string    `bson:"branchcode" json:"branchcode"`
	Submitted    bool      `bson:"vatsubmit" json:"vatsubmit"`
	CalcType     *int      `bson:"vatcalctype,omitempty" json:"vatcalctype,omitempty"`
	TotalAmount  *float64  `bson:"totalamount,omitempty" json:"totalamount,omitempty"`
}

type LedgerWHT struct {
	BranchCode    string          `bson:"branchcode" json:"branchcode,omitempty"`
	Organization  int             `bson:"organization" json:"organization,omitempty"`
	Number        string          `bson:"taxdocno" json:"taxdocno"`
	Date          time.Time       `bson:"taxdate" json:"taxdate"`
	Type          int             `bson:"taxtype" json:"taxtype"`
	ConditionType int             `bson:"conditiontaxtype" json:"conditiontaxtype"`
	CustomerType  int             `bson:"custtype" json:"custtype"`
	TaxID         string          `bson:"custtaxid" json:"custtaxid"`
	Submitted     bool            `bson:"taxsubmit" json:"taxsubmit"`
	SubmitMonth   int             `bson:"taxsubmitmonth" json:"taxsubmitmonth"`
	SubmitYear    int             `bson:"taxsubmityear" json:"taxsubmityear"`
	Details       []LedgerWHTLine `bson:"details" json:"details"`
	LegacyAmount  *float64        `bson:"taxamount,omitempty" json:"-"`
}

type LedgerWHTLine struct {
	Base   float64 `bson:"taxbase" json:"taxbase"`
	Rate   float64 `bson:"taxrate" json:"taxrate"`
	Amount float64 `bson:"taxamount" json:"taxamount"`
}

type JournalReader struct {
	journals *mongo.Collection
}

func NewJournalReader(journals *mongo.Collection) JournalReader {
	return JournalReader{journals}
}

func (r JournalReader) FindByNumber(ctx context.Context, shopID, docNo string) ([]LedgerJournal, error) {
	// A canceled journal can still occupy its number. Keep it visible to
	// reservation checks and let reconciliation reject it as a posted result.
	return r.find(ctx, bson.M{"shopid": shopID, "docno": docNo, "deletedat": nil}, bson.M{
		"_id": 0, "guidfixed": 1, "iscancel": 1, "createdat": 1, "updatedat": 1,
		"docno": 1, "documentref": 1, "docdate": 1, "bookcode": 1, "branchcode": 1, "docformat": 1,
		"exdocrefno": 1, "exdocrefdate": 1,
		"debtaccounttype": 1, "debtor.code": 1, "creditor.code": 1,
		"debtor.customertype": 1, "debtor.branchnumber": 1, "creditor.customertype": 1, "creditor.branchnumber": 1,
		"vats.organization": 1, "taxes.organization": 1, "taxes.branchcode": 1,
		"journaldetail.accountcode": 1, "journaldetail.debitamount": 1, "journaldetail.creditamount": 1,
		"vats.vatdocno": 1, "vats.vatdate": 1, "vats.vattype": 1, "vats.vatmode": 1, "vats.vatperiod": 1,
		"vats.vatyear": 1, "vats.vatbase": 1, "vats.vatrate": 1, "vats.vatamount": 1, "vats.exceptvat": 1,
		"vats.custtaxid": 1, "vats.branchcode": 1, "vats.vatsubmit": 1,
		"vats.vatcalctype": 1, "vats.totalamount": 1,
		"taxes.taxdocno": 1, "taxes.taxdate": 1, "taxes.taxtype": 1, "taxes.conditiontaxtype": 1, "taxes.custtype": 1,
		"taxes.custtaxid": 1, "taxes.taxsubmit": 1, "taxes.taxsubmitmonth": 1, "taxes.taxsubmityear": 1, "taxes.taxamount": 1,
		"taxes.details.taxbase": 1, "taxes.details.taxrate": 1, "taxes.details.taxamount": 1,
	})
}

var originalJournalFields = bson.M{
	"_id": 0, "guidfixed": 1, "docno": 1, "docdate": 1, "bookcode": 1, "documentref": 1, "createdat": 1, "updatedat": 1,
}

func (r JournalReader) FindByID(ctx context.Context, shopID, journalID string) (LedgerJournal, error) {
	return r.findActiveByID(ctx, shopID, journalID, originalJournalFields)
}

func (r JournalReader) FindWithholdingByID(ctx context.Context, shopID, journalID string) (LedgerJournal, error) {
	fields := maps.Clone(originalJournalFields)
	for _, field := range []string{"taxes.taxdocno", "taxes.taxamount", "taxes.details.taxbase", "taxes.details.taxamount"} {
		fields[field] = 1
	}
	return r.findActiveByID(ctx, shopID, journalID, fields)
}

func (r JournalReader) FindAdjustmentByID(ctx context.Context, shopID, journalID string) (LedgerJournal, error) {
	fields := maps.Clone(originalJournalFields)
	for _, field := range []string{"vats.vatdocno", "vats.vatbase", "vats.vatrate", "vats.vatamount", "vats.exceptvat"} {
		fields[field] = 1
	}
	return r.findActiveByID(ctx, shopID, journalID, fields)
}

func (r JournalReader) FindPaymentOriginalByID(ctx context.Context, shopID, journalID string) (LedgerJournal, error) {
	fields := maps.Clone(originalJournalFields)
	for _, field := range []string{"exdocrefno", "debtaccounttype", "debtor.code", "creditor.code", "vats.vatdocno"} {
		fields[field] = 1
	}
	return r.findActiveByID(ctx, shopID, journalID, fields)
}

func (r JournalReader) FindPaymentJournals(ctx context.Context, shopID, originalID, reference, date string) ([]LedgerJournal, error) {
	at, err := time.ParseInLocation(time.DateOnly, date, time.FixedZone("ICT", 7*3600))
	if err != nil || shopID == "" || originalID == "" || !validPaymentReference(reference) {
		return nil, ErrInput
	}
	primary, err := r.journals.Clone(options.Collection().SetReadPreference(readpref.Primary()))
	if err != nil {
		return nil, err
	}
	r.journals = primary
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	key := documentNumberKey(reference)
	values := bson.A{strings.TrimSpace(reference), key, strings.ToLower(key)}
	return r.find(ctx, bson.M{
		"shopid": shopID, "deletedat": nil, "iscancel": bson.M{"$ne": true}, "guidfixed": bson.M{"$ne": originalID},
		"docdate": bson.M{"$gte": at, "$lt": at.AddDate(0, 0, 1)},
		"$or":     bson.A{bson.M{"docno": bson.M{"$in": values}}, bson.M{"exdocrefno": bson.M{"$in": values}}},
	}, bson.M{
		"_id": 0, "guidfixed": 1, "docno": 1, "exdocrefno": 1, "docdate": 1, "debtaccounttype": 1, "debtor.code": 1, "creditor.code": 1,
		"journaldetail.debitamount": 1, "journaldetail.creditamount": 1,
	})
}

// FindByTaxInvoices returns the journals that already use one of these tax invoice numbers.
func (r JournalReader) FindByTaxInvoices(ctx context.Context, shopID string, numbers []string) ([]LedgerJournal, error) {
	cursor, err := r.journals.Find(ctx, bson.M{
		"shopid": shopID, "deletedat": nil, "vats.vatdocno": bson.M{"$in": numbers},
	}, options.Find().SetProjection(bson.M{
		"_id": 0, "docno": 1, "documentref": 1, "debtaccounttype": 1, "creditor.code": 1, "vats.vatdocno": 1,
	}))
	if err != nil {
		return nil, err
	}
	var journals []LedgerJournal
	err = cursor.All(ctx, &journals)
	return journals, err
}

func (r JournalReader) findActiveByID(ctx context.Context, shopID, journalID string, fields bson.M) (LedgerJournal, error) {
	// A secondary can still show a journal that was just revised or deleted.
	primary, err := r.journals.Clone(options.Collection().SetReadPreference(readpref.Primary()))
	if err != nil {
		return LedgerJournal{}, err
	}
	r.journals = primary
	journals, err := r.find(ctx, bson.M{"shopid": shopID, "guidfixed": journalID, "deletedat": nil, "iscancel": bson.M{"$ne": true}}, fields)
	if err != nil {
		return LedgerJournal{}, err
	}
	if len(journals) != 1 {
		return LedgerJournal{}, ErrNotFound
	}
	return journals[0], nil
}

func (r JournalReader) find(ctx context.Context, filter, fields bson.M) ([]LedgerJournal, error) {
	cursor, err := r.journals.Find(ctx, filter, options.Find().SetLimit(2).SetProjection(fields))
	if err != nil {
		return nil, err
	}
	var journals []LedgerJournal
	err = cursor.All(ctx, &journals)
	return journals, err
}

func ledgerDay(at time.Time) time.Time {
	if at.IsZero() {
		return at
	}
	year, month, day := at.In(time.FixedZone("ICT", 7*3600)).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

const (
	branchProofPrefix = "v2:"
	vatProofPrefix    = "v3:"
)

func journalProof(journal LedgerJournal) (string, error) {
	for _, vat := range journal.VAT {
		if vat.CalcType != nil || vat.TotalAmount != nil {
			return journalProofFor(journal, vatProofPrefix)
		}
	}
	return journalProofFor(journal, branchProofPrefix)
}

// Select the format from the stored reservation, never from the returned ledger data.
// Unprefixed reservations predate counterparty branches.
func journalProofFor(journal LedgerJournal, stored string) (string, error) {
	if journal.DocNo == "" || len(journal.DocNo) > 128 || strings.TrimSpace(journal.DocNo) != journal.DocNo ||
		journal.DocDate.IsZero() || strings.TrimSpace(journal.BookCode) == "" {
		return "", ErrInput
	}
	journal.DocDate = ledgerDay(journal.DocDate)
	// Reference fields have their own proof so saved ledger-v1 attempts keep
	// the same digest and can still be reopened across upgrades.
	journal.ExternalRef, journal.ExternalRefDate = "", nil
	journal.Lines = slices.Clone(journal.Lines)
	journal.VAT = slices.Clone(journal.VAT)
	journal.WHT = slices.Clone(journal.WHT)
	withVAT := strings.HasPrefix(stored, vatProofPrefix)
	withBranches := withVAT || strings.HasPrefix(stored, branchProofPrefix)
	if !withBranches {
		journal.Debtor = LedgerParty{Code: journal.Debtor.Code}
		journal.Creditor = LedgerParty{Code: journal.Creditor.Code}
		for i := range journal.VAT {
			journal.VAT[i].Organization = 0
		}
		for i := range journal.WHT {
			journal.WHT[i].Organization, journal.WHT[i].BranchCode = 0, ""
		}
	}
	for i := range journal.VAT {
		vat := &journal.VAT[i]
		vat.Date = ledgerDay(vat.Date)
		if !withVAT {
			vat.CalcType, vat.TotalAmount = nil, nil
		} else if vat.CalcType == nil || vat.TotalAmount == nil || *vat.CalcType < 0 || *vat.CalcType > 2 {
			return "", ErrInput
		}
	}
	for i := range journal.WHT {
		journal.WHT[i].Date = ledgerDay(journal.WHT[i].Date)
		row := journal.WHT[i]
		// The form only sends detail amounts. Legacy writers may also supply
		// a header total, with zero used as the default for an unset total.
		if row.LegacyAmount != nil && *row.LegacyAmount != 0 {
			total, valid := ledgerSatang(*row.LegacyAmount)
			detailTotal := sumWithholding(row.Details, func(line LedgerWHTLine) float64 { return line.Amount })
			if !valid || detailTotal == nil || total != *detailTotal {
				return "", ErrLedgerMismatch
			}
		}
		details, err := orderLedgerRows(journal.WHT[i].Details)
		if err != nil {
			return "", err
		}
		journal.WHT[i].Details = details
	}
	var err error
	if journal.Lines, err = orderLedgerRows(journal.Lines); err != nil {
		return "", err
	}
	if journal.VAT, err = orderLedgerRows(journal.VAT); err != nil {
		return "", err
	}
	if journal.WHT, err = orderLedgerRows(journal.WHT); err != nil {
		return "", err
	}
	content, err := json.Marshal(journal)
	if err != nil {
		return "", ErrInput
	}
	if withVAT {
		return vatProofPrefix + evidenceKey("ledger-v3", string(content)), nil
	}
	if withBranches {
		return branchProofPrefix + evidenceKey("ledger-v2", string(content)), nil
	}
	return evidenceKey("ledger-v1", string(content)), nil
}

func journalReferenceProof(journal LedgerJournal) string {
	date := ""
	if journal.ExternalRefDate != nil && !journal.ExternalRefDate.IsZero() {
		date = ledgerDay(*journal.ExternalRefDate).Format(time.DateOnly)
	}
	return evidenceKey("ledger-reference-v1", strings.TrimSpace(journal.ExternalRef), date)
}

func orderLedgerRows[T any](rows []T) ([]T, error) {
	type keyedRow struct {
		key string
		row T
	}
	keyed := make([]keyedRow, len(rows))
	for i, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return nil, ErrInput
		}
		keyed[i] = keyedRow{string(raw), row}
	}
	slices.SortStableFunc(keyed, func(a, b keyedRow) int { return strings.Compare(a.key, b.key) })
	sorted := make([]T, len(rows))
	for i, row := range keyed {
		sorted[i] = row.row
	}
	return sorted, nil
}

func ledgerSatang(amount float64) (int64, bool) {
	scaled := amount * 100
	rounded := math.Round(scaled)
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || rounded < 0 || rounded > float64(maxExactSatang) ||
		math.Abs(scaled-rounded) > 0.0001 {
		return 0, false
	}
	return int64(rounded), true
}
