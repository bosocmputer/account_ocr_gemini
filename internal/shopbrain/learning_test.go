package shopbrain

import (
	"context"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestLearningUsesVerifiedJournalVersionsOnly(t *testing.T) {
	uri := os.Getenv("SHOPBRAIN_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SHOPBRAIN_TEST_MONGO_URI not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	store := NewMongoFeedback(uri, "shopbrain_learning_"+primitive.NewObjectID().Hex())
	db, err := store.database(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	ledger := db.Collection("journals")
	if _, err := db.Collection("booking_drafts").InsertOne(ctx, bson.M{"shopid": "shop-a", "guidfixed": "unverified-ai-answer"}); err != nil {
		t.Fatal(err)
	}

	master, _, _ := fixture()
	groups := map[string]ImageGroup{"group-a": {GuidFixed: "group-a", ImageReferences: []rawImageRef{{DocumentImageGUID: "page-a"}}}}
	now := day(11)
	const blockedNumber = "blocked-post"
	approvals := map[string]JournalApproval{blockedNumber: {}}
	lookup := func(context.Context, string) (map[string]JournalApproval, error) { return approvals, nil }
	svc := NewService(nil)
	svc.now = func() time.Time { return now }
	svc.LedgerRevision = func(ctx context.Context, shopID string) (string, error) {
		return readJournalRevision(ctx, ledger, shopID, lookup)
	}
	var loads int
	svc.Load = func(ctx context.Context, shopID string) (*Brain, error) {
		loads++
		rows, decodeErrors, err := readCanonicalJournals(ctx, ledger, shopID, lookup, journalProj)
		if err != nil {
			return nil, err
		}
		return Build(master, rows, groups, decodeErrors, mechanicsOptions(now)), nil
	}
	advice := func() BookingAdvice {
		t.Helper()
		b, err := svc.Brain(ctx, "shop-a", false)
		if err != nil {
			t.Fatal(err)
		}
		return b.AdviseBooking(bookingBillFixture(), nil)
	}
	if got := advice(); got.Source != BookingNoHistory || len(got.Refs) != 0 {
		t.Fatalf("workflow drafts leaked into learning: %+v", got)
	}
	insert := func(shop string, j Journal) {
		t.Helper()
		data, err := bson.Marshal(j)
		if err != nil {
			t.Fatal(err)
		}
		var row bson.M
		if err := bson.Unmarshal(data, &row); err != nil {
			t.Fatal(err)
		}
		row["shopid"] = shop
		if _, err := ledger.InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	party := creditor("C1", "0105500000001")
	image := purchase("posted-from-image", 4, party, "51212", 100)
	image.DocumentRef = "group-a"
	image.CreatedAt = day(7)
	insert("shop-a", image)
	unverified := purchase("unverified-post", 5, party, "53000", 100)
	unverified.DocNo = blockedNumber
	insert("shop-a", unverified)
	insert("shop-b", purchase("outside", 5, party, "53000", 100))

	svc.InvalidateShop("shop-a")
	got := advice()
	if got.Source != BookingHistory || len(got.Refs) != 1 || got.Refs[0].ID != image.GuidFixed ||
		got.Refs[0].Source != SourceImage || !got.Refs[0].VersionAt.Equal(image.CreatedAt) {
		t.Fatalf("confirmed journal was not learned immediately: %+v", got)
	}
	manual := purchase("posted-manually", 3, party, "51212", 100)
	manual.CreatedAt = day(8)
	insert("shop-a", manual)
	if got := advice(); len(got.Refs) != 1 {
		t.Fatalf("cache unexpectedly reloaded inside the check interval: %+v", got)
	}
	now = now.Add(time.Minute)
	if got := advice(); got.Source != BookingHistory || len(got.Refs) != 2 {
		t.Fatalf("manual journal was not learned after the version check: %+v", got)
	}

	editedAt := day(9)
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": image.GuidFixed}, bson.M{"$set": bson.M{"journaldetail.0.accountcode": "53000", "updatedat": editedAt}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": manual.GuidFixed}, bson.M{"$set": bson.M{"deletedat": editedAt}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	got = advice()
	if got.Source != BookingHistory || len(got.Refs) != 1 || got.Refs[0].ID != image.GuidFixed ||
		!got.Refs[0].VersionAt.Equal(editedAt) || !hasBookingAccount(got.Lines, "53000", 10000) {
		t.Fatalf("edited or canceled ledger rows were not reconciled: %+v", got)
	}
	now = now.Add(time.Minute)
	if got := advice(); len(got.Refs) != 1 || loads != 4 {
		t.Fatalf("unchanged version rebuilt the entire brain: %d, %+v", loads, got)
	}
	approvedAt := day(10)
	approvals[blockedNumber] = JournalApproval{JournalID: unverified.GuidFixed, VersionAt: approvedAt}
	now = now.Add(time.Minute)
	if got := advice(); len(got.Refs) != 1 {
		t.Fatalf("an older ledger version was learned using a newer approval: %+v", got)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": unverified.GuidFixed}, bson.M{"$set": bson.M{"updatedat": approvedAt, "documentref": "group-a"}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := advice(); got.Source != BookingHistory || len(got.Refs) != 2 || !slices.ContainsFunc(got.Refs, func(ref BookingReference) bool {
		return ref.ID == unverified.GuidFixed && ref.VersionAt.Equal(approvedAt)
	}) {
		t.Fatalf("the verified ledger version did not become a reference: %+v", got)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": unverified.GuidFixed}, bson.M{"$set": bson.M{"docno": "renumbered", "documentref": ""}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := advice(); len(got.Refs) != 2 || !slices.ContainsFunc(got.Refs, func(ref BookingReference) bool {
		return ref.ID == unverified.GuidFixed && ref.Number == "renumbered" && ref.Source == SourceNoImage
	}) {
		t.Fatalf("renumbering or detaching a source did not refresh the reference: %+v", got)
	}
	if _, err := ledger.UpdateOne(ctx, bson.M{"guidfixed": unverified.GuidFixed}, bson.M{"$set": bson.M{"updatedat": editedAt}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := advice(); len(got.Refs) != 1 || got.Refs[0].ID != image.GuidFixed {
		t.Fatalf("renumbering bypassed the confirmed ledger version: %+v", got)
	}

	filter := bson.M{"guidfixed": image.GuidFixed}
	if _, err := ledger.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"iscancel": true}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := advice(); got.Source != BookingNoHistory || len(got.Refs) != 0 {
		t.Fatalf("cancellation without updatedat left a reference in the brain: %+v", got)
	}
	if _, err := ledger.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"iscancel": false}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := advice(); got.Source != BookingHistory || len(got.Refs) != 1 || got.Refs[0].ID != image.GuidFixed {
		t.Fatalf("restoring the journal without updatedat did not restore its reference: %+v", got)
	}
}

func TestLedgerInvalidationFencesAnOlderBrainBuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc := NewService(nil)
	started := make(chan struct{})
	release := make(chan struct{})
	old := &Brain{GeneratedAt: time.Now(), Version: 1}
	latest := &Brain{GeneratedAt: time.Now(), Version: 2}
	var calls atomic.Int32
	svc.Load = func(ctx context.Context, _ string) (*Brain, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return old, nil
		}
		return latest, nil
	}
	first := make(chan *Brain, 1)
	go func() {
		value, _ := svc.Brain(ctx, "shop-a", false)
		first <- value
	}()
	<-started
	svc.InvalidateShop("shop-a")
	newValue, err := svc.Brain(ctx, "shop-a", false)
	close(release)
	if err != nil || newValue != latest || <-first != latest {
		t.Fatalf("an old brain build survived invalidation: %+v %v", newValue, err)
	}
}
