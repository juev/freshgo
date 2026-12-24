package greader

import (
	"context"
	"net/http"
	"testing"

	"github.com/juev/freshgo/internal/store"
)

func TestDisableTagBatch(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		category := &store.Category{UserID: w.alice.ID, Name: "batch-category"}
		if err := w.db.CreateCategory(ctx, category); err != nil {
			t.Fatal(err)
		}
		feed := &store.Feed{UserID: w.alice.ID, CategoryID: category.ID, Name: "batch-feed", URL: "https://example.test/feed.xml"}
		if err := w.db.CreateFeed(ctx, feed); err != nil {
			t.Fatal(err)
		}
		tag := &store.Tag{UserID: w.alice.ID, Name: "batch-label"}
		if err := w.db.CreateTag(ctx, tag); err != nil {
			t.Fatal(err)
		}

		status, body := w.post(w.auth, "/reader/api/0/disable-tag", "s=user/-/label/batch-category&s=user/-/label/batch-label&s=user/-/label/batch-category")
		if status != http.StatusOK || body != "OK" {
			t.Fatalf("disable-tag batch: status %d, body %q; want OK", status, body)
		}
		moved, err := w.db.FeedByID(ctx, w.alice.ID, feed.ID)
		if err != nil || moved.CategoryID != store.DefaultCategoryID {
			t.Errorf("feed after deleting its category = %+v, %v; want the default category", moved, err)
		}
		categories, err := w.db.Categories(ctx, w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		if store.CategoryNamed(categories, "batch-category") != nil {
			t.Error("category remains after successful batch")
		}
		tags, err := w.db.Tags(ctx, w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		if store.TagNamed(tags, "batch-label") != nil {
			t.Error("label remains after successful batch")
		}
	})
}

func TestDisableTagBatchValidatesBeforeDeleting(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		category := &store.Category{UserID: w.alice.ID, Name: "kept-category"}
		if err := w.db.CreateCategory(ctx, category); err != nil {
			t.Fatal(err)
		}
		tag := &store.Tag{UserID: w.alice.ID, Name: "kept-label"}
		if err := w.db.CreateTag(ctx, tag); err != nil {
			t.Fatal(err)
		}

		status, body := w.post(w.auth, "/reader/api/0/disable-tag", "s=user/-/label/kept-category&s=user/-/label/missing-label")
		if status != http.StatusBadRequest {
			t.Fatalf("disable-tag invalid batch: status %d, body %q; want 400", status, body)
		}
		categories, err := w.db.Categories(ctx, w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		if store.CategoryNamed(categories, "kept-category") == nil {
			t.Error("valid category was deleted before the invalid target was rejected")
		}
		tags, err := w.db.Tags(ctx, w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		if store.TagNamed(tags, "kept-label") == nil {
			t.Error("label changed after invalid batch")
		}
	})
}
