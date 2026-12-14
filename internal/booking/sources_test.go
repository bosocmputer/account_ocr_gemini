package booking

import (
	"context"
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
)

func TestCatalogResolvesGroupsAndProtectsSourceVersion(t *testing.T) {
	s, ctx := testStore(t)
	groups := s.jobs.Database().Collection("documentImageGroups")
	const host = "account.blob.core.windows.net"
	const first = "https://" + host + "/container/shop-a/first.pdf"
	const second = "https://" + host + "/container/shop-a/second.png"
	page := func(id, uri string, order int) bson.M {
		return bson.M{"documentimageguid": id, "imageuri": uri, "xorder": order}
	}
	visible := []bson.M{page("two", second, 2), page("one", first+"?versionid=old&sig=one", 1)}
	_, err := groups.InsertMany(ctx, []interface{}{
		bson.M{"shopid": "shop-a", "guidfixed": "good", "imagereferences": visible},
		bson.M{"shopid": "shop-b", "guidfixed": "other-shop", "imagereferences": []bson.M{page("one", first, 1)}},
		bson.M{"shopid": "shop-a", "guidfixed": "bad-file", "imagereferences": []bson.M{page("one", "https://wrong.example/container/shop-a/malicious.pdf", 1)}},
		bson.M{"shopid": "shop-a", "guidfixed": "wrong-path", "imagereferences": []bson.M{page("one", "https://"+host+"/container/shop-b/malicious.pdf", 1)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog := NewCatalog(groups, host)
	initial, err := catalog.Resolve(ctx, "shop-a", []string{"good", "other-shop", "bad-file", "wrong-path"})
	if err != nil || len(initial) != 1 {
		t.Fatalf("expected only usable groups of the requesting shop: %+v, %v", initial, err)
	}
	source := initial["good"]
	manifest, err := catalog.Get(ctx, source)
	if err != nil || len(manifest.Pages) != 2 || manifest.Pages[0].ID != "one" {
		t.Fatalf("source pages are out of order: %+v, %v", manifest, err)
	}

	checkLink := func(want bool) {
		t.Helper()
		linked, err := catalog.JournalLinked(ctx, source, "j1", "JV1")
		if err != nil || linked != want {
			t.Fatalf("journal reverse link = %t, want %t: %v", linked, want, err)
		}
	}
	checkLink(false)
	refs := bson.A{
		bson.M{"module": "GL", "guidfixed": "other", "docno": "JV1"},
		bson.M{"module": "GL", "guidfixed": "j1", "docno": "other"},
		bson.M{"module": "other", "guidfixed": "j1", "docno": "JV1"},
	}
	setRefs := func() {
		t.Helper()
		if _, err := groups.UpdateOne(ctx, bson.M{"guidfixed": "good"}, bson.M{"$set": bson.M{"references": refs}}); err != nil {
			t.Fatal(err)
		}
	}
	setRefs()
	checkLink(false)
	refs = append(refs, bson.M{"module": "GL", "guidfixed": "j1", "docno": "JV1"})
	setRefs()
	checkLink(true)
	rewrite := func(ctx context.Context, uri string, order int) {
		t.Helper()
		_, err := groups.UpdateOne(ctx, bson.M{"shopid": "shop-a", "guidfixed": "good"}, bson.M{
			"$set": bson.M{"imagereferences": []bson.M{page("one", uri, order), page("two", second, 2)}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	rewrite(ctx, first+"?sig=renewed&versionid=old", 1)
	if _, err := catalog.Get(ctx, source); err != nil {
		t.Fatalf("short-lived authorization changed the source version: %v", err)
	}
	checkLink(true)
	rewrite(ctx, first+"?sig=renewed&versionid=new", 1)
	checkLink(false)
	if _, err := catalog.Get(ctx, source); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("blob version changed but old source was accepted: %v", err)
	}
	rewrite(ctx, first+"?sig=renewed&versionid=old", 3)
	if _, err := catalog.Get(ctx, source); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("page order changed but old source was accepted: %v", err)
	}
}
