//go:build integration

package paginate_test

import (
	"reflect"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/wimwenigerkind/paginate"
)

// CheckResult has no unique column of its own: (checked_at, scheduled_at,
// region) is the unique sort.
type CheckResult struct {
	MonitorID   int64     `gorm:"not null"`
	ScheduledAt time.Time `gorm:"not null"`
	Region      string    `gorm:"not null"`
	CheckedAt   time.Time `gorm:"not null"`
}

// planned runs one request the way a caller without GORM would: through
// PlanKeyset, with the SQL from Where and OrderBy. GORM only carries the
// statement to the database here.
func planned(t *testing.T, db *gorm.DB, table string, p *paginate.Paginator, req paginate.Request) paginate.Page[CheckResult] {
	t.Helper()
	plan, err := paginate.PlanKeyset[CheckResult](p, req)
	if err != nil {
		t.Fatalf("PlanKeyset(%+v): %v", req, err)
	}
	q := db.Table(table).Where("monitor_id = ?", 1)
	if where, args := plan.Where(nil); where != "" {
		q = q.Where(where, args...)
	}
	var rows []CheckResult
	if err := q.Order(plan.OrderBy()).Limit(plan.Fetch).Find(&rows).Error; err != nil {
		t.Fatalf("running the planned query: %v", err)
	}
	page, err := plan.Page(rows)
	if err != nil {
		t.Fatalf("KeysetPlan.Page(): %v", err)
	}
	return page
}

// A client paging through check results may land on either path for any
// request, so both have to agree on every page, byte for byte, given the
// other one's cursors.
func TestKeysetPlanMatchesKeysetOnPostgres(t *testing.T) {
	if sharedDSN == "" {
		t.Fatal("no PostgreSQL connection; TestMain did not start a container")
	}
	db, err := gorm.Open(postgres.Open(sharedDSN), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	table := tableNameFor(t)
	if err := db.Table(table).AutoMigrate(&CheckResult{}); err != nil {
		t.Fatalf("migrating %s: %v", table, err)
	}
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS " + table) })

	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	var rows []CheckResult
	for i := range 20 {
		scheduled := base.Add(time.Duration(i/3) * time.Minute)
		rows = append(rows, CheckResult{
			MonitorID:   1 + int64(i%5/4),
			ScheduledAt: scheduled,
			Region:      []string{"eu", "us", "ap"}[i%3],
			// Ties on checked_at across regions, with microseconds.
			CheckedAt: scheduled.Add(time.Duration(123456+i%2) * time.Microsecond),
		})
	}
	if err := db.Table(table).Create(&rows).Error; err != nil {
		t.Fatalf("seeding: %v", err)
	}

	a, err := paginate.NewAllowlist(paginate.AllowlistConfig{
		Fields:   map[string][]paginate.Column{"checked_at": {{Name: "checked_at"}, {Name: "scheduled_at"}}},
		Default:  "-checked_at",
		Tiebreak: paginate.Column{Name: "region"},
	})
	if err != nil {
		t.Fatalf("NewAllowlist(): %v", err)
	}
	p, err := paginate.New(paginate.Config{Allowlist: a, DefaultLimit: 4, MaxLimit: 100})
	if err != nil {
		t.Fatalf("New(): %v", err)
	}

	both := func(req paginate.Request) paginate.Page[CheckResult] {
		t.Helper()
		viaKeyset, err := paginate.Keyset[CheckResult](db.Table(table).Where("monitor_id = ?", 1), p, req)
		if err != nil {
			t.Fatalf("Keyset(%+v): %v", req, err)
		}
		viaPlan := planned(t, db, table, p, req)
		if !reflect.DeepEqual(viaKeyset, viaPlan) {
			t.Fatalf("pages differ for %+v\n Keyset: %+v\n   plan: %+v", req, viaKeyset, viaPlan)
		}
		return viaPlan
	}

	for _, sort := range []string{"-checked_at", "checked_at"} {
		t.Run(sort, func(t *testing.T) {
			req := paginate.Request{Sort: sort}
			var pages []paginate.Page[CheckResult]
			seen := map[CheckResult]bool{}
			for {
				page := both(req)
				pages = append(pages, page)
				for _, r := range page.Data {
					if seen[r] {
						t.Fatalf("row %+v came back twice", r)
					}
					seen[r] = true
				}
				if !page.Meta.HasMore {
					break
				}
				req.Cursor = page.Meta.NextCursor
			}
			// Four of the twenty rows belong to another monitor.
			if len(seen) != 16 {
				t.Errorf("forward walk returned %d rows, want 16", len(seen))
			}

			for i := len(pages) - 1; i > 0; i-- {
				req.Cursor = pages[i].Meta.PrevCursor
				if back := both(req); !reflect.DeepEqual(back.Data, pages[i-1].Data) {
					t.Errorf("backward from page %d returned %+v, want %+v", i+1, back.Data, pages[i-1].Data)
				}
			}
		})
	}
}
