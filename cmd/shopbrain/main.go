// Command shopbrain builds the per-shop brain (master data + booking patterns
// learned from saved journals) and writes it as brain.json and/or an
// Obsidian-style markdown vault. It only reads MongoDB.
//
//	MONGO_URI=... MONGO_DB_NAME=... go run ./cmd/shopbrain -shop <id>[,<id>...] -out ./shopbrain-out
//
// MONGO_URI / MONGO_DB_NAME come from the environment only; this command does
// not load .env, so it is always explicit which database it reads.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bosocmputer/account_ocr_gemini/configs"
	"github.com/bosocmputer/account_ocr_gemini/internal/shopbrain"
	"github.com/bosocmputer/account_ocr_gemini/internal/storage"
	"github.com/gin-gonic/gin"
)

func main() {
	shops := flag.String("shop", "", "shopid, or several separated by commas (required)")
	out := flag.String("out", "shopbrain-out", "output directory; each shop gets <out>/<shopid>/")
	format := flag.String("format", "both", "json | markdown | both")
	prev := flag.String("prev", "", "previous brain.json to diff against (single shop), or a directory holding <shopid>/brain.json")
	halfLife := flag.Float64("halflife", 180, "recency half-life in days for pattern weights")
	def := shopbrain.DefaultOptions(time.Now())
	minCons := flag.Float64("min-consistency", def.MinConsistency, "only predict from a key whose leading shape has at least this share (L1–L3)")
	minConsFmt := flag.Float64("min-consistency-format", def.MinConsistencyFormat, "same bar for L4 (docformat + book)")
	holdout := flag.String("holdout-cutoff", "", "report aggregate booking evaluation candidates at a Bangkok date (YYYY-MM-DD); writes no files")
	evaluate := flag.String("evaluate-holdout", "", "measure the booking flow against a reviewed JSON manifest")
	capture := flag.String("capture-holdout", "", "record live results in this new private JSON file; use with -evaluate-holdout and the original review manifest")
	replay := flag.String("replay-holdout", "", "score this capture offline; use with -evaluate-holdout and the reviewed manifest")
	partialReview := flag.Bool("holdout-partial-review", false, "allow offline replay to score a reviewed subset of the capture")
	geminiRates := flag.String("holdout-gemini-usd-per-million", "", "optional offline price estimate: input,cached input,output USD per million tokens for the captured model and tier")
	prepare := flag.String("prepare-holdout", "", "write private originals and review labels to a new directory without calling Gemini")
	var reviewGroups map[string]struct{}
	flag.Func("holdout-groups", "limit prepared originals to the listed comma-separated group IDs in one shop", func(value string) error {
		var err error
		reviewGroups, err = parseHoldoutGroups(value)
		return err
	})
	holdoutKind := flag.String("holdout-kind", "", "limit prepared originals to credit_note or debit_note")
	pageLimit := flag.Int("holdout-pages", 0, "maximum original pages to prepare or Gemini OCR calls to make")
	holdoutDocuments := flag.Int("holdout-documents-per-shop", 2, "maximum documents to prepare per shop")
	holdoutChecks := flag.Int("holdout-checks-per-shop", 20, "maximum original groups to try downloading per shop")
	proposalLimit := flag.Int("holdout-proposals", 0, "maximum Gemini fallback calls for -evaluate-holdout")
	serve := flag.String("serve", "", "instead of writing files, serve only the shop-brain HTTP routes on this address (e.g. :18299) for testing; needs MAIN_API_URL")
	flag.Parse()
	if *partialReview && *replay == "" {
		log.Fatal("-holdout-partial-review requires -replay-holdout")
	}
	var rates *holdoutGeminiRates
	if *geminiRates != "" {
		if *replay == "" {
			log.Fatal("-holdout-gemini-usd-per-million requires -replay-holdout")
		}
		parsed, err := parseHoldoutGeminiRates(*geminiRates)
		if err != nil {
			log.Fatal(err)
		}
		rates = &parsed
	}

	if *holdoutKind != "" && (*prepare == "" || (*holdoutKind != holdoutCreditNote && *holdoutKind != holdoutDebitNote)) {
		log.Fatal("-holdout-kind requires -prepare-holdout and credit_note or debit_note")
	}
	if reviewGroups != nil && (*prepare == "" || strings.TrimSpace(*shops) == "" || strings.Contains(*shops, ",")) {
		log.Fatal("-holdout-groups requires -prepare-holdout and exactly one shop")
	}
	if (*capture != "" || *replay != "") && *evaluate == "" {
		log.Fatal("-capture-holdout and -replay-holdout require -evaluate-holdout")
	}
	if *replay != "" {
		if *capture != "" || *serve != "" || *shops != "" || *holdout != "" || *prepare != "" || *pageLimit != 0 || *proposalLimit != 0 {
			log.Fatal("-replay-holdout uses the scope and budget already stored in the capture")
		}
		if err := replayHoldout(*evaluate, *replay, *partialReview, rates); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *serve == "" && *shops == "" && *evaluate == "" {
		flag.Usage()
		os.Exit(2)
	}
	if *evaluate != "" && (*serve != "" || *shops != "" || *holdout != "" || *prepare != "" || *pageLimit <= 0 || *proposalLimit < 0) {
		log.Fatal("-evaluate-holdout requires -holdout-pages and uses the shop IDs and cutoff dates in the manifest")
	}
	if *prepare != "" && (*holdout == "" || *pageLimit <= 0 || *holdoutDocuments <= 0 || *holdoutChecks <= 0) {
		log.Fatal("-prepare-holdout requires -shop, -holdout-cutoff and positive page, document and source check limits")
	}
	var cutoff time.Time
	if *holdout != "" {
		var err error
		cutoff, err = time.ParseInLocation(time.DateOnly, *holdout, time.FixedZone("ICT", 7*60*60))
		if err != nil || *serve != "" || strings.TrimSpace(*shops) == "" {
			log.Fatal("-holdout-cutoff requires YYYY-MM-DD and -shop and cannot be combined with -serve")
		}
	}
	configs.MONGO_URI = os.Getenv("MONGO_URI")
	configs.MONGO_DB_NAME = os.Getenv("MONGO_DB_NAME")
	configs.DOCUMENT_IMAGE_GROUP_COLLECTION = os.Getenv("DOCUMENT_IMAGE_GROUP_COLLECTION")
	if configs.MONGO_URI == "" || configs.MONGO_DB_NAME == "" {
		log.Fatal("set MONGO_URI and MONGO_DB_NAME in the environment")
	}
	if err := storage.InitMongoDB(); err != nil {
		if !cutoff.IsZero() || *evaluate != "" {
			log.Fatalf("holdout database connection failed (%T)", err)
		}
		log.Fatal(err)
	}
	defer storage.CloseMongoDB()

	if *evaluate != "" {
		if err := runBookingEvaluation(*evaluate, *capture, *pageLimit, *proposalLimit); err != nil {
			log.Fatal(err)
		}
		return
	}

	if *serve != "" {
		serveBrain(*serve)
		return
	}

	ids := strings.Split(*shops, ",")
	if *prepare != "" {
		if err := prepareBookingHoldout(*prepare, ids, cutoff, *pageLimit, *holdoutDocuments, *holdoutChecks, *holdoutKind, reviewGroups); err != nil {
			log.Fatal(err)
		}
		return
	}
	if !cutoff.IsZero() {
		if err := runHoldout(ids, cutoff); err != nil {
			log.Fatal(err)
		}
		return
	}
	failed := 0
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if err := run(id, *out, *format, *prev, *halfLife, *minCons, *minConsFmt, len(ids) > 1); err != nil {
			log.Printf("❌ %s: %v", id, err)
			failed++
		}
	}
	if failed > 0 {
		os.Exit(1)
	}
}

func runHoldout(ids []string, cutoff time.Time) error {
	report := struct {
		Cutoff time.Time       `json:"cutoff"`
		Shops  []holdoutReport `json:"shops"`
	}{Cutoff: cutoff}
	for i, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return fmt.Errorf("shop %d: missing shop ID", i+1)
		}
		journals, groups, decodeErrors, err := shopbrain.LoadHoldoutJournals(context.Background(), id)
		if err != nil {
			return fmt.Errorf("shop %d: holdout ledger read failed (%T)", i+1, err)
		}
		selection := shopbrain.SelectBookingHoldout(journals, groups, cutoff)
		report.Shops = append(report.Shops, holdoutReport{i + 1, decodeErrors, selection.Summary})
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

type holdoutReport struct {
	ShopNumber   int                             `json:"shop_number"`
	DecodeErrors int                             `json:"decode_errors"`
	Selection    shopbrain.BookingHoldoutSummary `json:"selection"`
}

func run(shopID, outDir, format, prevPath string, halfLife, minCons, minConsFmt float64, many bool) error {
	start := time.Now()
	ctx := context.Background()
	master, errsM, err := shopbrain.LoadMaster(ctx, shopID)
	if err != nil {
		return err
	}
	journals, groups, errsJ, err := shopbrain.LoadJournals(ctx, shopID)
	if err != nil {
		return err
	}
	opts := shopbrain.DefaultOptions(time.Now())
	opts.HalfLifeDays = halfLife
	opts.MinConsistency, opts.MinConsistencyFormat = minCons, minConsFmt
	b := shopbrain.Build(master, journals, groups, errsM+errsJ, opts)

	if prevPath != "" {
		p := prevPath
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			p = filepath.Join(p, shopID, "brain.json")
		} else if many {
			return fmt.Errorf("-prev must be a directory when several shops are given")
		}
		prev, err := readBrain(p)
		if err != nil {
			return fmt.Errorf("read -prev: %w", err)
		}
		if prev.Master.Shop.ShopID != shopID {
			return fmt.Errorf("-prev is for shop %s, not %s", prev.Master.Shop.ShopID, shopID)
		}
		b.Diff = shopbrain.Compare(prev, b).Capped()
	}

	dir := filepath.Join(outDir, shopID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if format == "json" || format == "both" {
		data, err := json.MarshalIndent(b, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "brain.json"), data, 0o644); err != nil {
			return err
		}
	}
	if format == "markdown" || format == "both" {
		if err := shopbrain.WriteVault(b, filepath.Join(dir, "vault")); err != nil {
			return err
		}
	}

	r, o, bl := b.Readiness, b.Backtest.Overall, b.Backtest.BaselinePartyDocformat
	log.Printf("✅ %s %s | journals %d (image %d, no_image %d, statement %d) groups %d decode-errors %d | patterns %d | backtest: predicted %d/%d acc %.0f%% full %.0f%% | baseline party+docformat: %d predicted acc %.0f%% full %.0f%% | insufficient=%t | %s",
		shopID, master.Shop.Name, r.Journals, r.BySource[shopbrain.SourceImage], r.BySource[shopbrain.SourceNoImage], r.BySource[shopbrain.SourceStatement],
		len(groups), r.DecodeErrors, len(b.Patterns), o.Predicted, o.Total, o.RateAcc*100, o.RateFull*100,
		bl.Predicted, bl.RateAcc*100, bl.RateFull*100, r.Insufficient, time.Since(start).Round(time.Millisecond))
	if b.Diff != nil {
		t := b.Diff.Totals
		log.Printf("   diff vs %s: added %d changed %d removed %d | patterns changed %d new %d gone %d",
			b.Diff.PrevGeneratedAt.Format(time.RFC3339), t.Added, t.Changed, t.Removed, t.PatternsChanged, t.PatternsNew, t.PatternsGone)
	}
	return nil
}

func readBrain(path string) (*shopbrain.Brain, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b shopbrain.Brain
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// serveBrain runs just the shop-brain routes (same handlers as cmd/api, under
// the same /billscan prefix) without the rest of the API — notably without
// batchocr.StartResume — so it can be tried against a real database safely.
func serveBrain(addr string) {
	configs.MAIN_API_URL = os.Getenv("MAIN_API_URL")
	if configs.MAIN_API_URL == "" {
		log.Fatal("set MAIN_API_URL for -serve")
	}
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	})
	h := &shopbrain.Handlers{Svc: shopbrain.NewService(shopbrain.NewOwnerVerifier(configs.MAIN_API_URL)), ReadPostingAccounts: shopbrain.LoadSelectedBookingAccounts}
	r.GET("/billscan/api/v1/shop-brain", h.GetShopBrain)
	r.GET("/billscan/api/v1/shop-brain/export", h.ExportShopBrain)
	log.Printf("serving shop-brain routes on %s (main API %s)", addr, configs.MAIN_API_URL)
	log.Fatal(r.Run(addr))
}
