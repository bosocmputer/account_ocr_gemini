package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/configs"
	"github.com/bosocmputer/account_ocr_gemini/internal/booking"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/bosocmputer/account_ocr_gemini/internal/storage"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type bookingProcessor struct {
	*booking.EvidenceReader
	*booking.DraftService
}

// registerBooking enables the booking pilot on explicit configuration.
// It authorizes booking work through the main API's shop membership list.
func registerBooking(router *gin.RouterGroup, verifier *shopbrain.OwnerVerifier, brain *shopbrain.Service, knowledge shopbrain.KnowledgeStore) func() {
	noop := func() {}
	if os.Getenv("BOOKING_ENABLED") != "true" {
		return noop
	}
	host := strings.TrimSpace(os.Getenv("BOOKING_BLOB_HOST"))
	model := cmp.Or(strings.TrimSpace(os.Getenv("BOOKING_OCR_MODEL_NAME")), configs.OCR_MODEL_NAME)
	if host == "" || configs.BRAIN_MONGO_URI == "" || configs.MAIN_API_URL == "" || configs.GEMINI_API_KEY == "" ||
		model == "" || knowledge == nil {
		slog.Warn("booking_configuration_missing")
		return noop
	}

	ctx, stop := context.WithCancel(context.Background())
	setup, cancelSetup := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSetup()
	client, err := mongo.Connect(setup, options.Client().ApplyURI(configs.BRAIN_MONGO_URI))
	if err != nil {
		stop()
		slog.Warn("booking_ocr_mongo_unavailable")
		return noop
	}
	disconnect := func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Disconnect(shutdown)
	}
	store := booking.NewStore(client.Database(configs.BRAIN_MONGO_DB))
	store.Logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := store.EnsureIndexes(setup); err != nil {
		stop()
		disconnect()
		slog.Warn("booking_ocr_store_unavailable")
		return noop
	}
	ocr, err := booking.NewGeminiOCR(ctx, configs.GEMINI_API_KEY, model)
	if err != nil {
		stop()
		disconnect()
		slog.Warn("booking_ocr_provider_unavailable")
		return noop
	}
	ocr.Logger = store.Logger
	ocr.UsageStore = store
	providers, telemetryErr := newBookingTelemetryProviders(setup)
	if telemetryErr == nil && providers != nil {
		store.Instrumentation, telemetryErr = booking.NewInstrumentation(providers.tracer, providers.meter)
		ocr.Instrumentation = store.Instrumentation
	}
	if telemetryErr != nil {
		slog.Warn("booking_telemetry_unavailable")
	}
	catalog := booking.NewCatalog(storage.GetMongoDB().Collection(configs.DOCUMENT_IMAGE_GROUP_COLLECTION), host)
	fetcher := booking.NewBlobFetcher(catalog)
	reader := &booking.EvidenceReader{
		Store: store, Model: model, Manifest: catalog.Get, Fetch: fetcher.Fetch, Extract: ocr.Extract,
	}
	drafts := &booking.DraftService{
		Store: store, LoadAccounts: shopbrain.LoadBookingAccounts, LoadSelectedAccounts: shopbrain.LoadSelectedBookingAccounts, Fallback: ocr.ProposeBooking,
		RefreshEvidence: reader.Read,
		CheckLedger:     brain.RecheckLedger,
		Advise: func(ctx context.Context, shopID string, bill shopbrain.BookingBill) (shopbrain.BookingAdvice, error) {
			b, err := brain.Brain(ctx, shopID, false)
			if err != nil {
				return shopbrain.BookingAdvice{}, err
			}
			items, err := knowledge.ListKnowledge(ctx, shopID)
			if err != nil {
				return shopbrain.BookingAdvice{}, err
			}
			return b.AdviseBooking(bill, items), nil
		},
	}
	brain.LedgerRevision = func(ctx context.Context, shopID string) (string, error) {
		return shopbrain.LoadLedgerRevision(ctx, shopID, store.JournalApprovals)
	}
	brain.Load = func(ctx context.Context, shopID string) (*shopbrain.Brain, error) {
		return shopbrain.LoadFromMongoWithApprovals(ctx, shopID, store.JournalApprovals)
	}
	ledger := booking.NewJournalReader(storage.GetMongoDB().Collection(storage.JournalsCollectionName))
	handlers := booking.Handlers{
		Store: store, Resolve: catalog.Resolve, CheckSourceReview: catalog.CheckReviewable,
		JournalLinked:  catalog.JournalLinked,
		DisablePosting: os.Getenv("BOOKING_POST_ENABLED") != "true",
		ReviewActor:    verifier.AuditUsername, ReviewAccounts: shopbrain.LoadBookingAccounts,
		Ledger: ledger.FindByNumber, OriginalLedger: ledger.FindByID,
		OriginalWithholding: ledger.FindWithholdingByID,
		OriginalAdjustment:  ledger.FindAdjustmentByID,
		OriginalPayment:     ledger.FindPaymentOriginalByID,
		PaymentJournals:     ledger.FindPaymentJournals,
		TaxInvoiceJournals:  ledger.FindByTaxInvoices,
		AttachmentReader:    reader,
		OnLedgerConfirmed:   brain.InvalidateShop,
		Authorize: func(ctx context.Context, token, shopID string) error {
			return bookingPermission(verifier.VerifyMember(ctx, token, shopID))
		},
		AuthorizePosting: func(ctx context.Context, token, shopID string) error {
			return bookingPermission(verifier.Verify(ctx, token, shopID))
		},
	}
	handlers.Register(router.Group("/api/v1/booking"))
	worker := booking.NewWorker(store, bookingProcessor{EvidenceReader: reader, DraftService: drafts})
	done := make(chan struct{})
	reconciliationDone := make(chan struct{})
	go func() {
		defer close(reconciliationDone)
		handlers.RunSaveReconciliation(ctx)
	}()
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	return func() {
		stop()
		<-done
		<-reconciliationDone
		_ = ocr.Close()
		if providers != nil {
			shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := providers.shutdown(shutdown); err != nil {
				slog.Warn("booking_telemetry_shutdown_incomplete")
			}
		}
		disconnect()
	}
}

func bookingPermission(err error) error {
	switch {
	case errors.Is(err, shopbrain.ErrNotMember), errors.Is(err, shopbrain.ErrNotOwner):
		return booking.ErrForbidden
	case errors.Is(err, shopbrain.ErrUnauthorized):
		return booking.ErrUnauthenticated
	default:
		return err
	}
}
