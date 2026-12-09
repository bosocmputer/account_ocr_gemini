package booking

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const evidenceSchemaVersion = "8"

const (
	ObservationFound    = "found"
	ObservationMissing  = "missing"
	ObservationUnclear  = "unclear"
	maxNewReadsPerStage = 3
)

var (
	ErrMorePages       = errors.New("booking evidence has more pages to read")
	evidenceFieldNames = []string{
		"document_type", "document_number", "document_date",
		"seller_name", "seller_tax_id", "seller_branch",
		"buyer_name", "buyer_tax_id", "buyer_branch",
		"currency", "subtotal", "vat", "withholding", "withholding_base", "total", "payment", "items",
	}
	optionalEvidenceFieldNames = []string{
		"original_invoice_number", "original_taxable_base", "corrected_taxable_base", "adjustment_base", "adjustment_vat", "adjustment_total",
		"payment_reference", "payment_invoice_number", "paid_amount",
		"vat_taxable_base", "vat_exempt_base", "net_payable", "retention", "withholding_breakdown", "vat_rate", "withholding_rate",
	}
)

type Media struct {
	Type string
	Data []byte
}

type Observed struct {
	State string `bson:"state" json:"state"`
	Text  string `bson:"text" json:"text"`
}

type ExtractedPage struct {
	Fields       map[string]Observed `bson:"fields" json:"fields"`
	InputTokens  int32               `bson:"input_tokens" json:"input_tokens"`
	OutputTokens int32               `bson:"output_tokens" json:"output_tokens"`
	TotalTokens  int32               `bson:"total_tokens" json:"total_tokens"`
}

type PageRef struct {
	FileID     string `bson:"file_id" json:"file_id"`
	FileNumber int    `bson:"file_number" json:"file_number"`
	PageNumber int    `bson:"page_number" json:"page_number"`
	ReadID     string `bson:"read_id,omitempty" json:"read_id,omitempty"`
	ErrorCode  string `bson:"error_code,omitempty" json:"error_code,omitempty"`
}

type Evidence struct {
	ID     string    `bson:"_id" json:"evidence_id"`
	Source Source    `bson:",inline" json:"source"`
	Model  string    `bson:"model" json:"model"`
	Schema string    `bson:"schema" json:"schema"`
	Pages  []PageRef `bson:"pages" json:"pages"`
}

type EvidenceReader struct {
	Store    *Store
	Model    string
	Manifest func(context.Context, Source) (Manifest, error)
	Fetch    func(context.Context, string, BlobPage) (Media, error)
	Extract  func(context.Context, Media) (ExtractedPage, error)
}

func decodePage(data []byte) (ExtractedPage, error) {
	var result struct {
		Fields map[string]Observed `json:"fields"`
	}
	if len(data) > 64<<10 {
		return ExtractedPage{}, ErrInput
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return ExtractedPage{}, ErrInput
	}
	page := ExtractedPage{Fields: result.Fields}
	if !page.valid() {
		return ExtractedPage{}, ErrInput
	}
	return page, nil
}

func (p ExtractedPage) valid() bool {
	if p.InputTokens < 0 || p.OutputTokens < 0 || p.TotalTokens < 0 {
		return false
	}
	for _, name := range evidenceFieldNames {
		if _, ok := p.Fields[name]; !ok {
			return false
		}
	}
	for name, field := range p.Fields {
		if !validEvidenceField(name, field) {
			return false
		}
	}
	return true
}

func validEvidenceField(name string, field Observed) bool {
	if !slices.Contains(evidenceFieldNames, name) && !slices.Contains(optionalEvidenceFieldNames, name) {
		return false
	}
	limit := 512
	if name == "items" {
		limit = 8 << 10
	}
	switch field.State {
	case ObservationFound:
		return strings.TrimSpace(field.Text) != "" && len(field.Text) <= limit
	case ObservationMissing, ObservationUnclear:
		return field.Text == ""
	default:
		return false
	}
}

func (r EvidenceReader) Read(ctx context.Context, source Source) (string, error) {
	manifest, err := r.Manifest(ctx, source)
	if errors.Is(err, ErrSourceChanged) || errors.Is(err, ErrNotFound) {
		return "", &ProcessingError{Code: "source_changed"}
	}
	if err != nil {
		return "", &ProcessingError{Code: "source_unavailable", Retryable: true}
	}
	if manifest.Source != source || len(manifest.Pages) == 0 {
		return "", &ProcessingError{Code: "source_changed"}
	}

	id := evidenceKey(source.ShopID, source.GroupID, source.Version, r.Model, evidenceSchemaVersion)
	if _, err := r.Store.GetEvidence(ctx, source.ShopID, id); err == nil {
		return id, nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	result := Evidence{ID: id, Source: source, Model: r.Model, Schema: evidenceSchemaVersion, Pages: []PageRef{}}
	remaining := maxNewReadsPerStage
	for i, file := range manifest.Pages {
		refs, err := r.readFile(ctx, source, file, i+1, &remaining)
		if err != nil {
			return "", err
		}
		result.Pages = append(result.Pages, refs...)
	}
	return id, insertMissing(ctx, r.Store.evidenceCollection(), id, result)
}

func (r EvidenceReader) readFile(ctx context.Context, source Source, file BlobPage, fileNumber int, remaining *int) ([]PageRef, error) {
	ref := PageRef{FileID: file.ID, FileNumber: fileNumber, PageNumber: 1}
	media, err := r.Fetch(ctx, source.ShopID, file)
	if err != nil {
		return evidenceFileIssue(ref, err)
	}
	contentID := fileDigest(media.Data)
	fileKey := sourceFileKey(source, fileNumber)
	if err := r.Store.pinFile(ctx, source.ShopID, fileKey, contentID); errors.Is(err, ErrSourceChanged) {
		return nil, &ProcessingError{Code: "source_changed"}
	} else if err != nil {
		return nil, err
	}
	pages, err := openMediaPages(ctx, media)
	if err != nil {
		return evidenceFileIssue(ref, err)
	}
	defer pages.close()
	refs := make([]PageRef, 0, pages.count)
	for page := 1; page <= pages.count; page++ {
		ref := PageRef{FileID: file.ID, FileNumber: fileNumber, PageNumber: page}
		id := evidenceKey(source.ShopID, contentID, media.Type, strconv.Itoa(page), r.Model, evidenceSchemaVersion)
		_, err := r.Store.GetPage(ctx, source.ShopID, id)
		switch {
		case err == nil:
			r.Store.logPageUsage(ctx, true, ExtractedPage{})
			ref.ReadID = id
		case errors.Is(err, ErrNotFound):
			if *remaining == 0 {
				return nil, ErrMorePages
			}
			input, err := pages.read(ctx, page)
			if err != nil {
				issues, failure := evidenceFileIssue(ref, err)
				if failure != nil {
					return nil, failure
				}
				refs = append(refs, issues...)
				continue
			}
			*remaining = *remaining - 1
			read, err := r.Extract(ctx, input)
			if err != nil {
				issues, failure := evidenceFileIssue(ref, err)
				if failure != nil {
					return nil, failure
				}
				refs = append(refs, issues...)
				continue
			}
			r.Store.logPageUsage(ctx, false, read)
			if !read.valid() {
				return nil, &ProcessingError{Code: "provider_invalid_output", Retryable: true}
			}
			if err := r.Store.putPage(ctx, source.ShopID, id, read); err != nil {
				return nil, err
			}
			ref.ReadID = id
		default:
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func evidenceFileIssue(ref PageRef, err error) ([]PageRef, error) {
	var failure *ProcessingError
	if errors.As(err, &failure) && !failure.Retryable {
		ref.ErrorCode = failure.Code
		return []PageRef{ref}, nil
	}
	return nil, err
}

func evidenceKey(parts ...string) string {
	encoded, _ := json.Marshal(parts)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (s *Store) evidenceCollection() *mongo.Collection {
	return s.jobs.Database().Collection("booking_ocr_evidence")
}

func (s *Store) pageCollection() *mongo.Collection {
	return s.jobs.Database().Collection("booking_ocr_pages")
}

func (s *Store) GetEvidence(ctx context.Context, shopID, id string) (Evidence, error) {
	var evidence Evidence
	err := s.evidenceCollection().FindOne(ctx, bson.M{"_id": id, "shopid": shopID}).Decode(&evidence)
	return evidence, mapNotFound(err)
}

type storedPage struct {
	ID            string `bson:"_id"`
	ShopID        string `bson:"shopid"`
	ExtractedPage `bson:",inline"`
}

func (s *Store) GetPage(ctx context.Context, shopID, id string) (ExtractedPage, error) {
	var page storedPage
	err := s.pageCollection().FindOne(ctx, bson.M{"_id": id, "shopid": shopID}).Decode(&page)
	return page.ExtractedPage, mapNotFound(err)
}

func (s *Store) putPage(ctx context.Context, shopID, id string, page ExtractedPage) error {
	return insertMissing(ctx, s.pageCollection(), id, storedPage{ID: id, ShopID: shopID, ExtractedPage: page})
}

func sourceFileKey(source Source, fileNumber int) string {
	return evidenceKey(source.ShopID, source.GroupID, source.Version, strconv.Itoa(fileNumber))
}

func fileDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *Store) pinFile(ctx context.Context, shopID, id, digest string) error {
	files := s.jobs.Database().Collection("booking_ocr_files")
	if err := insertMissing(ctx, files, id, bson.M{"_id": id, "shopid": shopID, "digest": digest}); err != nil {
		return err
	}
	return s.verifyFilePin(ctx, shopID, id, digest)
}

func (s *Store) verifyFilePin(ctx context.Context, shopID, id, digest string) error {
	files := s.jobs.Database().Collection("booking_ocr_files")
	err := files.FindOne(ctx, bson.M{"_id": id, "shopid": shopID, "digest": digest}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ErrSourceChanged
	}
	return err
}

func insertMissing(ctx context.Context, collection *mongo.Collection, id string, document any) error {
	_, err := collection.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$setOnInsert": document}, options.Update().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}
