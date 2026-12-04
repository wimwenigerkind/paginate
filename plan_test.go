package paginate

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// checkRow is shaped like a check result: no single unique column, so the
// sort runs over (checked_at, scheduled_at, region).
type checkRow struct {
	MonitorID   string
	ScheduledAt time.Time
	Region      string
	CheckedAt   time.Time
	Status      int16
}

func checkAllowlist() AllowlistConfig {
	return AllowlistConfig{
		Fields:   map[string][]Column{"checked_at": {{Name: "checked_at"}, {Name: "scheduled_at"}}},
		Default:  "-checked_at",
		Tiebreak: Column{Name: "region"},
	}
}

// checkRows has ties on checked_at and on scheduled_at, and times with
// microseconds, which is what the store holds.
func checkRows() []checkRow {
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	var rows []checkRow
	for i := range 4 {
		scheduled := base.Add(time.Duration(i) * time.Minute)
		for j, region := range []string{"eu", "us", "ap"} {
			rows = append(rows, checkRow{
				MonitorID:   "m1",
				ScheduledAt: scheduled,
				Region:      region,
				// Two regions report in the same microsecond.
				CheckedAt: scheduled.Add(time.Duration(123456+min(j, 1)) * time.Microsecond),
				Status:    int16(j),
			})
		}
	}
	return rows
}

func compareColumn(a, b checkRow, column string) int {
	switch column {
	case "checked_at":
		return a.CheckedAt.Compare(b.CheckedAt)
	case "scheduled_at":
		return a.ScheduledAt.Compare(b.ScheduledAt)
	case "region":
		return strings.Compare(a.Region, b.Region)
	}
	panic("unknown column " + column)
}

// execute stands in for the database: it applies a plan's seek, order and
// limit to rows, the way the SQL from Where and OrderBy would.
func execute(plan KeysetPlan[checkRow], rows []checkRow) []checkRow {
	cmp := func(a, b checkRow) int {
		for _, k := range plan.Order {
			if c := compareColumn(a, b, k.Column); c != 0 {
				if k.Desc {
					return -c
				}
				return c
			}
		}
		return 0
	}
	var seek *checkRow
	if plan.Seek != nil {
		seek = &checkRow{}
		for i, k := range plan.Order {
			switch k.Column {
			case "checked_at":
				seek.CheckedAt = plan.Seek[i].(time.Time)
			case "scheduled_at":
				seek.ScheduledAt = plan.Seek[i].(time.Time)
			case "region":
				seek.Region = plan.Seek[i].(string)
			}
		}
	}

	var out []checkRow
	for _, r := range rows {
		if seek == nil || cmp(r, *seek) > 0 {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, cmp)
	if len(out) > plan.Fetch {
		out = out[:plan.Fetch]
	}
	return out
}

// fakeDB is a dry-run GORM handle whose queries return what execute returns
// for the request in flight, so Keyset and KeysetPlan see the same rows.
func fakeDB(t *testing.T, p *Paginator, rows []checkRow, req *Request) *gorm.DB {
	t.Helper()
	db, _ := dryRun(t)
	err := db.Callback().Query().After("paginate:capture").Register("paginate:rows", func(d *gorm.DB) {
		plan, err := PlanKeyset[checkRow](p, *req)
		if err != nil {
			_ = d.AddError(err)
			return
		}
		dest := d.Statement.Dest.(*[]checkRow)
		*dest = execute(plan, rows)
	})
	if err != nil {
		t.Fatalf("registering rows callback: %v", err)
	}
	return db
}

func bothPages(t *testing.T, db *gorm.DB, p *Paginator, rows []checkRow, req Request) Page[checkRow] {
	t.Helper()
	viaKeyset, err := Keyset[checkRow](db.Model(&checkRow{}), p, req)
	if err != nil {
		t.Fatalf("Keyset(%+v): %v", req, err)
	}
	plan, err := PlanKeyset[checkRow](p, req)
	if err != nil {
		t.Fatalf("PlanKeyset(%+v): %v", req, err)
	}
	viaPlan, err := plan.Page(execute(plan, rows))
	if err != nil {
		t.Fatalf("KeysetPlan.Page(): %v", err)
	}
	if !reflect.DeepEqual(viaKeyset, viaPlan) {
		t.Fatalf("pages differ for %+v\n Keyset: %+v\n   plan: %+v", req, viaKeyset, viaPlan)
	}
	return viaPlan
}

func TestKeysetPlanMatchesKeyset(t *testing.T) {
	rows := checkRows()
	p := testPaginator(t, checkAllowlist())
	var req Request
	db := fakeDB(t, p, rows, &req)

	want := slices.Clone(rows)
	slices.SortFunc(want, func(a, b checkRow) int {
		if c := b.CheckedAt.Compare(a.CheckedAt); c != 0 {
			return c
		}
		if c := b.ScheduledAt.Compare(a.ScheduledAt); c != 0 {
			return c
		}
		return strings.Compare(b.Region, a.Region)
	})

	// Walk forward to the last page, then back to the first, comparing both
	// paths at every step. Each cursor comes out of the step before, so a
	// cursor from either path is fed to both.
	req = Request{Limit: 5}
	var pages []Page[checkRow]
	for {
		page := bothPages(t, db, p, rows, req)
		pages = append(pages, page)
		if !page.Meta.HasMore {
			break
		}
		req.Cursor = page.Meta.NextCursor
	}

	var got []checkRow
	for _, page := range pages {
		got = append(got, page.Data...)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("forward walk returned\n%+v\nwant\n%+v", got, want)
	}
	if len(pages) != 3 {
		t.Fatalf("forward walk took %d pages, want 3", len(pages))
	}
	if pages[0].Meta.PrevCursor != "" {
		t.Error("first page has a prev cursor")
	}
	if last := pages[len(pages)-1]; last.Meta.NextCursor != "" || len(last.Data) != 2 {
		t.Errorf("last page = %d rows, next cursor %q; want 2 rows and none", len(last.Data), last.Meta.NextCursor)
	}

	for i := len(pages) - 1; i > 0; i-- {
		req.Cursor = pages[i].Meta.PrevCursor
		back := bothPages(t, db, p, rows, req)
		if !reflect.DeepEqual(back.Data, pages[i-1].Data) {
			t.Errorf("backward from page %d returned\n%+v\nwant\n%+v", i+1, back.Data, pages[i-1].Data)
		}
		if !back.Meta.HasMore {
			t.Errorf("backward page %d reports no page after it", i)
		}
		if (back.Meta.PrevCursor != "") != (i > 1) {
			t.Errorf("backward page %d prev cursor = %q", i, back.Meta.PrevCursor)
		}
	}

	req = Request{Limit: 5, Sort: "checked_at"}
	if page := bothPages(t, fakeDB(t, p, nil, &req), p, nil, req); len(page.Data) != 0 || page.Data == nil || page.Meta.HasMore {
		t.Errorf("empty result = %+v, want [] and no more", page)
	}
}

func TestKeysetPlanRendersKeysetSQL(t *testing.T) {
	at := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		cfg    AllowlistConfig
		sort   string
		cursor func(*testing.T, *Paginator) string
		where  string
		order  string
	}{
		{
			name:  "first page",
			cfg:   postAllowlist(),
			sort:  "-created_at",
			order: "created_at DESC, id DESC",
		},
		{
			name: "forward",
			cfg:  postAllowlist(),
			sort: "-created_at",
			cursor: func(t *testing.T, p *Paginator) string {
				return mustCursor(t, p, "-created_at", forward, at, 7)
			},
			where: "(created_at, id) < (?, ?)",
			order: "created_at DESC, id DESC",
		},
		{
			name: "backward",
			cfg:  postAllowlist(),
			sort: "-created_at",
			cursor: func(t *testing.T, p *Paginator) string {
				return mustCursor(t, p, "-created_at", backward, at, 7)
			},
			where: "(created_at, id) > (?, ?)",
			order: "created_at ASC, id ASC",
		},
		{
			name: "mixed directions",
			cfg:  mixedAllowlist(),
			sort: "-recent_title",
			cursor: func(t *testing.T, p *Paginator) string {
				keys, err := p.allow.resolve("-recent_title")
				if err != nil {
					t.Fatalf("resolve(): %v", err)
				}
				c, err := encodeCursor(keys, forward, map[string]any{"created_at": at, "title": "hello", "id": int64(7)})
				if err != nil {
					t.Fatalf("encodeCursor(): %v", err)
				}
				return c
			},
			where: "((created_at < ?) OR (created_at = ? AND title > ?) OR (created_at = ? AND title = ? AND id < ?))",
			order: "created_at DESC, title ASC, id DESC",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, captured := dryRun(t)
			p := testPaginator(t, tt.cfg)
			req := Request{Limit: 10, Sort: tt.sort}
			if tt.cursor != nil {
				req.Cursor = tt.cursor(t, p)
			}

			if _, err := Keyset[post](db.Model(&post{}), p, req); err != nil {
				t.Fatalf("Keyset(): %v", err)
			}
			plan, err := PlanKeyset[post](p, req)
			if err != nil {
				t.Fatalf("PlanKeyset(): %v", err)
			}

			where, args := plan.Where(nil)
			if where != tt.where {
				t.Errorf("Where() = %q, want %q", where, tt.where)
			}
			if got := plan.OrderBy(); got != tt.order {
				t.Errorf("OrderBy() = %q, want %q", got, tt.order)
			}
			if plan.Fetch != 11 {
				t.Errorf("Fetch = %d, want 11", plan.Fetch)
			}

			// Keyset's statement with identifiers unquoted carries the same
			// predicate and the same arguments, followed by the limit.
			plain := strings.NewReplacer("`posts`.", "", "`", "").Replace(captured.sql)
			if where != "" && !strings.Contains(plain, "WHERE "+where+" ORDER BY") {
				t.Errorf("Keyset SQL %q does not carry %q", plain, where)
			}
			if !reflect.DeepEqual(append(args, plan.Fetch), captured.vars) {
				t.Errorf("args %#v plus Fetch differ from Keyset's vars %#v", args, captured.vars)
			}
		})
	}
}

func TestKeysetPlanFields(t *testing.T) {
	p := testPaginator(t, checkAllowlist())

	first, err := PlanKeyset[checkRow](p, Request{})
	if err != nil {
		t.Fatalf("PlanKeyset(): %v", err)
	}
	wantOrder := []OrderKey{{"checked_at", true}, {"scheduled_at", true}, {"region", true}}
	if !reflect.DeepEqual(first.Order, wantOrder) {
		t.Errorf("Order = %+v, want %+v", first.Order, wantOrder)
	}
	if first.Seek != nil {
		t.Errorf("Seek = %v on the first page, want nil", first.Seek)
	}
	if first.Fetch != DefaultLimit+1 {
		t.Errorf("Fetch = %d, want %d", first.Fetch, DefaultLimit+1)
	}
	if where, args := first.Where(nil); where != "" || args != nil {
		t.Errorf("Where() = %q, %v on the first page, want nothing", where, args)
	}

	row := checkRows()[4]
	keys, err := p.allow.resolve("")
	if err != nil {
		t.Fatalf("resolve(): %v", err)
	}
	cursor, err := cursorAt(keys, first.plan.bound, backward, row)
	if err != nil {
		t.Fatalf("cursorAt(): %v", err)
	}
	back, err := PlanKeyset[checkRow](p, Request{Cursor: cursor})
	if err != nil {
		t.Fatalf("PlanKeyset(): %v", err)
	}
	wantOrder = []OrderKey{{"checked_at", false}, {"scheduled_at", false}, {"region", false}}
	if !reflect.DeepEqual(back.Order, wantOrder) {
		t.Errorf("backward Order = %+v, want %+v", back.Order, wantOrder)
	}
	wantSeek := []any{row.CheckedAt, row.ScheduledAt, row.Region}
	if !reflect.DeepEqual(back.Seek, wantSeek) {
		t.Errorf("Seek = %#v, want %#v", back.Seek, wantSeek)
	}

	// A driver that binds times with whole seconds only gets them as text.
	where, args := back.Where(func(v any) (string, any) {
		if t, ok := v.(time.Time); ok {
			return "toDateTime64(?, 6, 'UTC')", t.UTC().Format("2006-01-02 15:04:05.000000")
		}
		return "?", v
	})
	wantWhere := "(checked_at, scheduled_at, region) > (toDateTime64(?, 6, 'UTC'), toDateTime64(?, 6, 'UTC'), ?)"
	if where != wantWhere {
		t.Errorf("Where() = %q, want %q", where, wantWhere)
	}
	wantArgs := []any{"2026-12-04 10:01:00.123457", "2026-12-04 10:01:00.000000", "us"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("Where() args = %#v, want %#v", args, wantArgs)
	}
}

// Postgres and ClickHouse both hold microseconds. A seek value that lost any
// of them would skip or repeat the rows sharing the boundary's second.
func TestKeysetPlanKeepsTimePrecision(t *testing.T) {
	p := testPaginator(t, checkAllowlist())
	zone := time.FixedZone("CET", 3600)
	row := checkRow{
		CheckedAt:   time.Date(2026, 12, 4, 11, 0, 0, 123456000, zone),
		ScheduledAt: time.Date(2026, 12, 4, 10, 59, 59, 999999000, time.UTC),
		Region:      "eu",
	}

	plan, err := PlanKeyset[checkRow](p, Request{Limit: 1})
	if err != nil {
		t.Fatalf("PlanKeyset(): %v", err)
	}
	page, err := plan.Page([]checkRow{row, row})
	if err != nil {
		t.Fatalf("Page(): %v", err)
	}

	next, err := PlanKeyset[checkRow](p, Request{Limit: 1, Cursor: page.Meta.NextCursor})
	if err != nil {
		t.Fatalf("PlanKeyset(next): %v", err)
	}
	for i, want := range []time.Time{row.CheckedAt, row.ScheduledAt} {
		got, ok := next.Seek[i].(time.Time)
		if !ok {
			t.Fatalf("Seek[%d] is %T, want time.Time", i, next.Seek[i])
		}
		if !got.Equal(want) || got.Nanosecond() != want.Nanosecond() {
			t.Errorf("Seek[%d] = %v, want %v", i, got, want)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("Seek[%d] encodes as %s, want %s", i, gotJSON, wantJSON)
		}
	}

	// The decoded values put back into a row encode to the same cursor.
	again, err := plan.Page([]checkRow{{CheckedAt: next.Seek[0].(time.Time), ScheduledAt: next.Seek[1].(time.Time), Region: "eu"}, row})
	if err != nil {
		t.Fatalf("Page(): %v", err)
	}
	if again.Meta.NextCursor != page.Meta.NextCursor {
		t.Errorf("re-encoded cursor = %q, want %q", again.Meta.NextCursor, page.Meta.NextCursor)
	}
}

func TestPlanKeysetRejects(t *testing.T) {
	type draft struct {
		ID          int64
		PublishedAt *time.Time
	}
	nullable := AllowlistConfig{
		Fields:   map[string][]Column{"published_at": {{Name: "published_at"}}},
		Default:  "-published_at",
		Tiebreak: Column{Name: "id"},
	}

	plan := func(req Request) func(*Paginator) error {
		return func(p *Paginator) error {
			_, err := PlanKeyset[post](p, req)
			return err
		}
	}
	tests := []struct {
		name    string
		cfg     AllowlistConfig
		call    func(*Paginator) error
		wantErr error
	}{
		{"negative limit", postAllowlist(), plan(Request{Limit: -1}), ErrInvalidLimit},
		{"limit over the maximum", postAllowlist(), plan(Request{Limit: DefaultMaxLimit + 1}), ErrLimitTooLarge},
		{"unknown sort field", postAllowlist(), plan(Request{Sort: "password_hash"}), ErrUnknownSort},
		{"malformed cursor", postAllowlist(), plan(Request{Cursor: "!!!"}), ErrInvalidCursor},
		{"sort column missing from the row", checkAllowlist(), plan(Request{}), ErrUnsortableField},
		{"nullable sort column", nullable, func(p *Paginator) error {
			_, err := PlanKeyset[draft](p, Request{})
			return err
		}, ErrUnsortableField},
		{"no paginator", postAllowlist(), func(*Paginator) error {
			_, err := PlanKeyset[post](nil, Request{})
			return err
		}, ErrConfig},
		{"plan not from PlanKeyset", postAllowlist(), func(*Paginator) error {
			_, err := KeysetPlan[post]{}.Page(nil)
			return err
		}, ErrConfig},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(testPaginator(t, tt.cfg)); !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
