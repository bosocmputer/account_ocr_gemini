package shopbrain

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/configs"
	"github.com/bosocmputer/account_ocr_gemini/internal/storage"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

var journalProj = proj(
	"guidfixed", "docno", "docdate", "exdocrefdate", "documentref", "batchid", "docformat", "bookcode", "branchcode", "accountdescription", "debtaccounttype",
	"creditor.code", "creditor.taxid", "creditor.branchnumber", "creditor.names.code", "creditor.names.name", "creditor.names.isdelete",
	"debtor.code", "debtor.taxid", "debtor.branchnumber", "debtor.names.code", "debtor.names.name", "debtor.names.isdelete",
	"journaldetail.accountcode", "journaldetail.accountname", "journaldetail.debitamount", "journaldetail.creditamount",
	"vats.vatmode", "vats.vattype", "vats.vatrate", "vats.vatbase", "vats.vatamount", "vats.exceptvat", "vats.custtaxid", "vats.custname", "vats.ischecked", "vats.vatdocno", "vats.vatdate",
	"taxes.taxtype", "taxes.conditiontaxtype", "taxes.custtype", "taxes.custtaxid", "taxes.taxamount", "taxes.ischecked",
	"taxes.details.taxbase", "taxes.details.taxrate", "taxes.details.taxamount", "taxes.details.description",
	"createdat", "updatedat",
)

var groupProj = proj("guidfixed", "status", "imagereferences.imageuri", "imagereferences.documentimageguid", "imagereferences.name")

type JournalApproval struct {
	JournalID string
	VersionAt time.Time
}

// JournalApprovals returns booking reservations keyed by journal number within
// one shop. An empty journal ID means posting has not yet been verified.
type JournalApprovals func(context.Context, string) (map[string]JournalApproval, error)

type journalApprovalIndex struct {
	byNumber map[string]JournalApproval
	byID     map[string]time.Time
}

func (a journalApprovalIndex) canLearn(number, id string, version time.Time) bool {
	// A malformed or incomplete write may be missing its image reference.
	// The reserved number still blocks it until the ledger record is verified.
	if approval, tracked := a.byNumber[number]; tracked && (approval.JournalID == "" || approval.JournalID != id || version.Before(approval.VersionAt)) {
		return false
	}
	// Checked versions also follow the same journal if it is renumbered later.
	return !version.Before(a.byID[id])
}

func journalApprovals(ctx context.Context, shopID string, read JournalApprovals) (journalApprovalIndex, error) {
	if read == nil {
		return journalApprovalIndex{}, nil
	}
	marks, err := read(ctx, shopID)
	if err != nil {
		return journalApprovalIndex{}, err
	}
	index := journalApprovalIndex{byNumber: marks, byID: make(map[string]time.Time)}
	for _, mark := range marks {
		if mark.JournalID != "" && mark.VersionAt.After(index.byID[mark.JournalID]) {
			index.byID[mark.JournalID] = mark.VersionAt
		}
	}
	return index, nil
}

// LoadJournals reads the shop's active journals and their image
// groups with two find({shopid}) queries; the join happens in memory.
func LoadJournals(ctx context.Context, shopID string) ([]Journal, map[string]ImageGroup, int, error) {
	return loadJournals(ctx, shopID, nil)
}

// LoadHoldoutJournals includes the printed reference for duplicate screening
// only. Live recommendations do not need to load these numbers.
func LoadHoldoutJournals(ctx context.Context, shopID string) ([]Journal, map[string]ImageGroup, int, error) {
	projection := maps.Clone(journalProj)
	projection["exdocrefno"] = 1
	return loadProjectedJournals(ctx, shopID, nil, projection)
}

func loadJournals(ctx context.Context, shopID string, read JournalApprovals) ([]Journal, map[string]ImageGroup, int, error) {
	return loadProjectedJournals(ctx, shopID, read, journalProj)
}

func loadProjectedJournals(ctx context.Context, shopID string, read JournalApprovals, projection bson.M) ([]Journal, map[string]ImageGroup, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	journals, errs, err := readCanonicalJournals(ctx, storage.GetMongoDB().Collection(storage.JournalsCollectionName), shopID, read, projection)
	if err != nil {
		return nil, nil, errs, err
	}
	// configs.LoadConfig() sets this default; the CLI does not call LoadConfig (it would read .env).
	groupColl := configs.DOCUMENT_IMAGE_GROUP_COLLECTION
	if groupColl == "" {
		groupColl = "documentImageGroups"
	}
	var groups []ImageGroup
	n, err := findAll(ctx, groupColl, shopFilter(shopID), groupProj, &groups)
	errs += n
	if err != nil {
		return nil, nil, errs, err
	}
	byGuid := make(map[string]ImageGroup, len(groups))
	for _, g := range groups {
		byGuid[g.GuidFixed] = g
	}
	return journals, byGuid, errs, nil
}

func activeJournalFilter(shopID string) bson.M {
	filter := shopFilter(shopID)
	filter["iscancel"] = bson.M{"$ne": true}
	return filter
}

func readCanonicalJournals(ctx context.Context, ledger *mongo.Collection, shopID string, read JournalApprovals, projection bson.M) ([]Journal, int, error) {
	var journals []Journal
	errs, err := findAllIn(ctx, ledger, activeJournalFilter(shopID), projection, &journals)
	if err != nil {
		return nil, errs, err
	}
	approvals, err := journalApprovals(ctx, shopID, read)
	if err != nil {
		return nil, errs, err
	}
	// Read workflow state after the ledger snapshot. The reservation predates
	// the GL write, and confirming a newer version cannot validate an older row.
	journals = slices.DeleteFunc(journals, func(j Journal) bool {
		return !approvals.canLearn(j.DocNo, j.GuidFixed, journalVersionAt(j.UpdatedAt, j.CreatedAt, j.DocDate))
	})
	return journals, errs, nil
}

// LoadLedgerRevision reads posting identities, source links and dates.
// Deletions and cancellations change the active set even without updatedat.
func LoadLedgerRevision(ctx context.Context, shopID string, read JournalApprovals) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return readJournalRevision(ctx, storage.GetMongoDB().Collection(storage.JournalsCollectionName), shopID, read)
}

func readJournalRevision(ctx context.Context, ledger *mongo.Collection, shopID string, read JournalApprovals) (string, error) {
	var rows []struct {
		ID           string    `bson:"guidfixed"`
		DocNo        string    `bson:"docno"`
		GroupID      string    `bson:"documentref"`
		DocDate      time.Time `bson:"docdate"`
		OriginalDate time.Time `bson:"exdocrefdate"`
		CreatedAt    time.Time `bson:"createdat"`
		UpdatedAt    time.Time `bson:"updatedat"`
	}
	skipped, err := findAllIn(ctx, ledger, activeJournalFilter(shopID), proj("guidfixed", "docno", "documentref", "docdate", "exdocrefdate", "createdat", "updatedat"), &rows)
	if err != nil {
		return "", err
	}
	approvals, err := journalApprovals(ctx, shopID, read)
	if err != nil {
		return "", err
	}
	type version struct {
		ID, Number, Group      string
		At, Date, OriginalDate int64
	}
	versions := make([]version, 0, len(rows))
	for _, row := range rows {
		at := journalVersionAt(row.UpdatedAt, row.CreatedAt, row.DocDate)
		if approvals.canLearn(row.DocNo, row.ID, at) {
			versions = append(versions, version{ID: row.ID, Number: row.DocNo, Group: row.GroupID, At: at.UnixMilli(), Date: row.DocDate.UnixMilli(), OriginalDate: row.OriginalDate.UnixMilli()})
		}
	}
	slices.SortFunc(versions, func(a, b version) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), cmp.Compare(a.At, b.At), strings.Compare(a.Number, b.Number),
			strings.Compare(a.Group, b.Group), cmp.Compare(a.Date, b.Date), cmp.Compare(a.OriginalDate, b.OriginalDate))
	})
	hash := sha256.New()
	if err := json.NewEncoder(hash).Encode(struct {
		Rows    []version
		Skipped int
	}{versions, skipped}); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func journalVersionAt(updated, created, docDate time.Time) time.Time {
	if !updated.IsZero() {
		return updated
	}
	if !created.IsZero() {
		return created
	}
	return docDate
}
