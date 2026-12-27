package store

import (
	"context"
	"errors"
	"testing"
)

// consoleStores is testStores with the console and multipart tables
// emptied too.
func consoleStores(t *testing.T) map[string]*Store {
	t.Helper()
	out := testStores(t)
	for _, s := range out {
		for _, tbl := range []string{"console_users", "console_identities", "console_sessions", "multipart_uploads", "multipart_parts"} {
			if _, err := s.db.Exec("DELETE FROM " + tbl); err != nil {
				t.Fatal(err)
			}
		}
	}
	return out
}

func TestConsoleUsers(t *testing.T) {
	for name, s := range consoleStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			admin := &ConsoleUser{Username: "admin", DisplayName: "Administrator", Role: RoleAdmin, PasswordHash: "h", MustChangePassword: true}
			if err := s.CreateConsoleUser(ctx, admin); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateConsoleUser(ctx, &ConsoleUser{Username: "admin", Role: RoleViewer, PasswordHash: "h"}); !errors.Is(err, ErrConflict) {
				t.Fatalf("duplicate username: %v", err)
			}
			viewer := &ConsoleUser{Username: "eve", Role: RoleViewer, PasswordHash: "h"}
			if err := s.CreateConsoleUser(ctx, viewer); err != nil {
				t.Fatal(err)
			}
			if n, err := s.CountConsoleUsers(ctx); err != nil || n != 2 {
				t.Fatalf("count %d %v", n, err)
			}
			got, err := s.GetConsoleUserByName(ctx, "admin")
			if err != nil || got.ID != admin.ID || !got.MustChangePassword || got.Role != RoleAdmin || got.CreatedAt == 0 || got.LastLoginAt != 0 {
				t.Fatalf("by name: %+v %v", got, err)
			}
			if _, err := s.GetConsoleUser(ctx, 999999); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing user: %v", err)
			}

			viewerRole := RoleViewer
			if _, err := s.UpdateConsoleUser(ctx, admin.ID, ConsoleUserChange{Role: &viewerRole}); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("demoting the last admin: %v", err)
			}
			if err := s.DeleteConsoleUser(ctx, admin.ID); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("deleting the last admin: %v", err)
			}
			adminRole, name, no := RoleAdmin, "Eve", false
			u, err := s.UpdateConsoleUser(ctx, viewer.ID, ConsoleUserChange{Role: &adminRole, DisplayName: &name, MustChangePassword: &no})
			if err != nil || u.Role != RoleAdmin || u.DisplayName != "Eve" || u.PasswordHash != "h" {
				t.Fatalf("promote: %+v %v", u, err)
			}
			// Two admins now: either may go.
			if _, err := s.UpdateConsoleUser(ctx, admin.ID, ConsoleUserChange{Role: &viewerRole}); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteConsoleUser(ctx, viewer.ID); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("eve is the last admin now: %v", err)
			}
			if err := s.DeleteConsoleUser(ctx, admin.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteConsoleUser(ctx, admin.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleting twice: %v", err)
			}
			if err := s.RecordConsoleLogin(ctx, viewer.ID, 1234); err != nil {
				t.Fatal(err)
			}
			list, err := s.ListConsoleUsers(ctx)
			if err != nil || len(list) != 1 || list[0].Username != "eve" || list[0].LastLoginAt != 1234 {
				t.Fatalf("list: %+v %v", list, err)
			}
		})
	}
}

// Two password changes that both checked the old one: only the first counts.
func TestPasswordChangeNeedsTheHashItChecked(t *testing.T) {
	for name, s := range consoleStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			u := &ConsoleUser{Username: "eve", Role: RoleViewer, PasswordHash: "old"}
			if err := s.CreateConsoleUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			old, first, second := "old", "first", "second"
			if _, err := s.UpdateConsoleUser(ctx, u.ID, ConsoleUserChange{PasswordHash: &first, IfPasswordHash: &old}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.UpdateConsoleUser(ctx, u.ID, ConsoleUserChange{PasswordHash: &second, IfPasswordHash: &old}); !errors.Is(err, ErrStalePassword) {
				t.Fatalf("stale change: %v", err)
			}
			if got, _ := s.GetConsoleUser(ctx, u.ID); got.PasswordHash != first {
				t.Fatalf("password hash %q", got.PasswordHash)
			}
		})
	}
}

func TestConsoleSessions(t *testing.T) {
	for name, s := range consoleStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			u := &ConsoleUser{Username: "admin", Role: RoleAdmin, PasswordHash: "h"}
			other := &ConsoleUser{Username: "other", Role: RoleAdmin, PasswordHash: "h"}
			for _, x := range []*ConsoleUser{u, other} {
				if err := s.CreateConsoleUser(ctx, x); err != nil {
					t.Fatal(err)
				}
			}
			long := string(make([]byte, 600))
			for i, cs := range []*ConsoleSession{
				{ID: "a", UserID: u.ID, CreatedAt: 100, LastSeenAt: 100, UserAgent: long, IP: "10.0.0.1"},
				{ID: "b", UserID: u.ID, CreatedAt: 200, LastSeenAt: 300},
				{ID: "c", UserID: u.ID, CreatedAt: 50, LastSeenAt: 900},
				{ID: "d", UserID: other.ID, CreatedAt: 100, LastSeenAt: 100},
			} {
				if err := s.CreateConsoleSession(ctx, cs); err != nil {
					t.Fatal(i, err)
				}
			}
			got, err := s.GetConsoleSession(ctx, "a")
			if err != nil || got.UserID != u.ID || len(got.UserAgent) != 512 || got.IP != "10.0.0.1" {
				t.Fatalf("get: %+v %v", got, err)
			}
			list, err := s.ListConsoleSessions(ctx, u.ID)
			if err != nil || len(list) != 3 || list[0].ID != "c" || list[1].ID != "b" {
				t.Fatalf("list: %+v %v", list, err)
			}
			if err := s.TouchConsoleSession(ctx, "a", 1000); err != nil {
				t.Fatal(err)
			}
			if err := s.TouchConsoleSession(ctx, "a", 500); err != nil { // never backwards
				t.Fatal(err)
			}
			if got, _ := s.GetConsoleSession(ctx, "a"); got.LastSeenAt != 1000 {
				t.Fatalf("touch: %+v", got)
			}
			// idle before 400 drops b; created before 60 drops c.
			if n, err := s.DeleteExpiredConsoleSessions(ctx, 400, 60); err != nil || n != 3 {
				// d (last seen 100) is idle too
				t.Fatalf("expired: %d %v", n, err)
			}
			if err := s.CreateConsoleSession(ctx, &ConsoleSession{ID: "e", UserID: u.ID, CreatedAt: 1000, LastSeenAt: 1000}); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteConsoleSessions(ctx, u.ID, "a"); err != nil {
				t.Fatal(err)
			}
			if list, _ := s.ListConsoleSessions(ctx, u.ID); len(list) != 1 || list[0].ID != "a" {
				t.Fatalf("after revoking others: %+v", list)
			}
			if err := s.DeleteConsoleSession(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteConsoleSession(ctx, "a"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleting twice: %v", err)
			}
			// Deleting a user takes its sessions along.
			s.CreateConsoleSession(ctx, &ConsoleSession{ID: "f", UserID: other.ID, CreatedAt: 1, LastSeenAt: 1})
			if err := s.DeleteConsoleUser(ctx, other.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GetConsoleSession(ctx, "f"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("session outlived its user: %v", err)
			}
		})
	}
}

func TestDeadJobsRetryAndDiscard(t *testing.T) {
	for name, s := range consoleStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			put(t, s, "id1", "r2", "a.jpg", 100)
			put(t, s, "id2", "r2", "b.jpg", 50)
			for _, k := range []string{"a.jpg", "b.jpg"} {
				if _, err := s.Delete(ctx, "images", k); err != nil {
					t.Fatal(err)
				}
			}
			jobs, total, err := s.ListJobs(ctx, false, 10, 0)
			if err != nil || total != 2 || len(jobs) != 2 {
				t.Fatalf("queued: %+v %d %v", jobs, total, err)
			}
			for _, j := range jobs {
				if err := s.JobDead(ctx, j.Job, "boom"); err != nil {
					t.Fatal(err)
				}
			}
			dead, total, err := s.ListJobs(ctx, true, 1, 0)
			if err != nil || total != 2 || len(dead) != 1 || dead[0].DiedAt == 0 || dead[0].NextAt != 0 || dead[0].LastError != "boom" || dead[0].Attempts != 1 {
				t.Fatalf("dead page 1: %+v %d %v", dead, total, err)
			}
			page2, _, _ := s.ListJobs(ctx, true, 1, 1)
			if len(page2) != 1 || page2[0].ID == dead[0].ID {
				t.Fatalf("dead page 2: %+v", page2)
			}

			if err := s.RetryDeadJob(ctx, dead[0].ID); err != nil {
				t.Fatal(err)
			}
			if err := s.RetryDeadJob(ctx, dead[0].ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("retrying twice: %v", err)
			}
			queued, total, _ := s.ListJobs(ctx, false, 10, 0)
			if total != 1 || queued[0].ID != dead[0].ID || queued[0].Attempts != 0 || queued[0].NextAt > s.nowMs() || queued[0].DiedAt != 0 {
				t.Fatalf("back in the queue: %+v", queued)
			}
			if due, _ := s.DueJobs(ctx, 10); len(due) != 1 {
				t.Fatalf("not due: %+v", due)
			}

			if err := s.DiscardDeadJob(ctx, page2[0].ID); err != nil {
				t.Fatal(err)
			}
			if err := s.DiscardDeadJob(ctx, page2[0].ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("discarding twice: %v", err)
			}
			if _, total, _ := s.ListJobs(ctx, true, 10, 0); total != 0 {
				t.Fatalf("dead left: %d", total)
			}
			// Nothing was released: the copies may still be on the backend.
			if got := used(t, s, "r2"); got != 150 {
				t.Fatalf("used %d", got)
			}
		})
	}
}

func TestActiveUploads(t *testing.T) {
	for name, s := range consoleStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for i, u := range []*Upload{
				{ID: "u2", Bucket: "images", Key: "b", Backend: "r2", Path: "p2", BackendUploadID: "x", CreatedAt: 200},
				{ID: "u1", Bucket: "docs", Key: "a", Backend: "oci-a", Path: "p1", BackendUploadID: "y", CreatedAt: 100},
				{ID: "u3", Bucket: "images", Key: "c", Backend: "r2", Path: "p3", BackendUploadID: "z", CreatedAt: 300},
			} {
				if err := s.CreateUpload(ctx, u); err != nil {
					t.Fatal(i, err)
				}
			}
			for n, size := range []int64{10, 20} {
				if err := s.Reserve(ctx, "part"+string(rune('a'+n)), "r2", 1000, size, "p2", "part"); err != nil {
					t.Fatal(err)
				}
				if err := s.PutPart(ctx, "part"+string(rune('a'+n)), "u2", Part{Number: n + 1, Size: size, ETag: "e", BackendETag: "b"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.AbortUpload(ctx, "u3"); err != nil {
				t.Fatal(err)
			}
			all, err := s.ActiveUploads(ctx, "", 10)
			if err != nil || len(all) != 2 || all[0].ID != "u1" || all[1].ID != "u2" || all[1].Parts != 2 || all[1].Bytes != 30 || all[0].Parts != 0 {
				t.Fatalf("all: %+v %v", all, err)
			}
			only, err := s.ActiveUploads(ctx, "images", 10)
			if err != nil || len(only) != 1 || only[0].Key != "b" {
				t.Fatalf("images: %+v %v", only, err)
			}
			if n, b, err := s.UploadTotals(ctx); err != nil || n != 2 || b != 30 {
				t.Fatalf("totals %d %d %v", n, b, err)
			}

			// A dead abort job takes its upload record with it when discarded.
			jobs, _, _ := s.ListJobs(ctx, false, 10, 0)
			if len(jobs) != 1 || jobs[0].Kind != JobAbortUpload {
				t.Fatalf("jobs %+v", jobs)
			}
			if err := s.JobDead(ctx, jobs[0].Job, "gone"); err != nil {
				t.Fatal(err)
			}
			if err := s.DiscardDeadJob(ctx, jobs[0].ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.UploadByID(ctx, "u3"); !errors.Is(err, ErrNoSuchUpload) {
				t.Fatalf("aborting upload kept: %v", err)
			}
		})
	}
}

func TestBucketObjects(t *testing.T) {
	for name, s := range consoleStores(t) {
		t.Run(name, func(t *testing.T) {
			put(t, s, "id1", "r2", "a.jpg", 100)
			put(t, s, "id2", "oci-a", "b.jpg", 50)
			got, err := s.BucketObjects(context.Background())
			if err != nil || got["images"] != [2]int64{2, 150} || len(got) != 1 {
				t.Fatalf("%v %v", got, err)
			}
		})
	}
}
