package booking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var ErrSourceChanged = errors.New("booking source version changed")

type BlobPage struct {
	ID    string `bson:"documentimageguid" json:"id"`
	URL   string `bson:"imageuri" json:"-"`
	Order int    `bson:"xorder" json:"order"`
}

type Manifest struct {
	Source Source
	Pages  []BlobPage
}

// Catalog reads the existing groups without writing to the accounting DB.
// The allowlisted host comes from server configuration.
type Catalog struct {
	groups   *mongo.Collection
	blobHost string
}

func NewCatalog(groups *mongo.Collection, blobHost string) *Catalog {
	return &Catalog{groups: groups, blobHost: strings.ToLower(blobHost)}
}

type imageGroup struct {
	ID    string     `bson:"guidfixed"`
	Pages []BlobPage `bson:"imagereferences"`
}

var sourceProjection = bson.M{"guidfixed": 1, "imagereferences": 1, "_id": 0}

func (c *Catalog) Resolve(ctx context.Context, shopID string, groupIDs []string) (map[string]Source, error) {
	out := make(map[string]Source, len(groupIDs))
	if len(groupIDs) == 0 {
		return out, nil
	}
	filter := bson.M{"shopid": shopID, "guidfixed": bson.M{"$in": groupIDs}, "deletedat": nil}
	cursor, err := c.groups.Find(ctx, filter, options.Find().SetProjection(sourceProjection))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var group imageGroup
		if err := cursor.Decode(&group); err != nil {
			return nil, err
		}
		if manifest, ok := c.manifest(shopID, group); ok {
			out[group.ID] = manifest.Source
		}
	}
	return out, cursor.Err()
}

func (c *Catalog) Get(ctx context.Context, source Source) (Manifest, error) {
	var group imageGroup
	filter := bson.M{"shopid": source.ShopID, "guidfixed": source.GroupID, "deletedat": nil}
	if err := c.groups.FindOne(ctx, filter, options.FindOne().SetProjection(sourceProjection)).Decode(&group); err != nil {
		return Manifest{}, mapNotFound(err)
	}
	manifest, ok := c.manifest(source.ShopID, group)
	if !ok || manifest.Source.Version != source.Version {
		return Manifest{}, ErrSourceChanged
	}
	return manifest, nil
}

func (c *Catalog) manifest(shopID string, group imageGroup) (Manifest, bool) {
	if len(group.Pages) == 0 {
		return Manifest{}, false
	}
	slices.SortStableFunc(group.Pages, func(a, b BlobPage) int {
		switch {
		case a.Order < b.Order:
			return -1
		case a.Order > b.Order:
			return 1
		default:
			return 0
		}
	})
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, page := range group.Pages {
		stableURL, ok := c.blobIdentity(shopID, page.URL)
		if !ok || !identifier.MatchString(page.ID) {
			return Manifest{}, false
		}
		// Hash the ordered file identity rather than an expiring SAS
		// credential. URL version and snapshot selectors identify content.
		if err := encoder.Encode([2]string{page.ID, stableURL}); err != nil {
			return Manifest{}, false
		}
	}
	source := Source{ShopID: shopID, GroupID: group.ID, Version: hex.EncodeToString(hash.Sum(nil))}
	return Manifest{Source: source, Pages: group.Pages}, true
}

func (c *Catalog) blobIdentity(shopID, raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || c.blobHost == "" || u.Scheme != "https" || !strings.EqualFold(u.Host, c.blobHost) ||
		u.User != nil || u.Fragment != "" || u.Path != path.Clean(u.Path) || u.RawPath != "" {
		return "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] != shopID || parts[2] == "" {
		return "", false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || query.Has("comp") || query.Has("restype") {
		return "", false
	}
	version := make(url.Values)
	for _, key := range []string{"versionid", "snapshot"} {
		if query.Has(key) {
			version[key] = query[key]
		}
	}
	u.Host, u.RawQuery, u.ForceQuery = c.blobHost, version.Encode(), false
	return u.String(), true
}

// CheckReviewable binds the review to the same files the worker will read.
func (c *Catalog) CheckReviewable(ctx context.Context, source Source) error {
	var row struct {
		ID         string     `bson:"guidfixed"`
		Pages      []BlobPage `bson:"imagereferences"`
		References bson.A     `bson:"references"`
	}
	filter := bson.M{"shopid": source.ShopID, "guidfixed": source.GroupID, "deletedat": nil}
	projection := bson.M{"guidfixed": 1, "imagereferences": 1, "references": 1, "_id": 0}
	if err := c.groups.FindOne(ctx, filter, options.FindOne().SetProjection(projection)).Decode(&row); err != nil {
		return mapNotFound(err)
	}
	if len(row.References) != 0 {
		return ErrLedgerExists
	}
	if len(row.Pages) != 1 {
		return ErrVersionConflict
	}
	manifest, ok := c.manifest(source.ShopID, imageGroup{ID: row.ID, Pages: row.Pages})
	if !ok || manifest.Source != source {
		return ErrSourceChanged
	}
	return nil
}

// JournalLinked checks the reverse reference and the original files in one
// read. Multiple journals may legitimately share a group of scanned pages.
func (c *Catalog) JournalLinked(ctx context.Context, source Source, journalID, docNo string) (bool, error) {
	var group imageGroup
	filter := bson.M{
		"shopid": source.ShopID, "guidfixed": source.GroupID, "deletedat": nil,
		"references": bson.M{"$elemMatch": bson.M{"module": "GL", "guidfixed": journalID, "docno": docNo}},
	}
	err := c.groups.FindOne(ctx, filter, options.FindOne().SetProjection(sourceProjection)).Decode(&group)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	manifest, ok := c.manifest(source.ShopID, group)
	return ok && manifest.Source == source, nil
}
