package paginate

import (
	"strings"

	"github.com/wimwenigerkind/paginate/internal/model"
)

// KeysetPlan is a keyset request resolved without a database, for running the
// query yourself against a store GORM does not reach. It shares its cursor and
// Meta code with Keyset, so the two issue byte-identical cursors for the same
// rows and a client may switch between them in the middle of paging.
//
// Run the query with Where, OrderBy and LIMIT Fetch, then hand the rows to
// Page.
type KeysetPlan[T any] struct {
	// Order is the sort the query must apply. When paging backward every
	// direction is already flipped; Page restores display order.
	Order []OrderKey
	// Seek holds the cursor row's values, parallel to Order and typed like the
	// fields of T they were read from. It is nil on the first page.
	Seek []any
	// Fetch is how many rows to ask for: the limit plus one, so that Page can
	// tell whether another page follows.
	Fetch int

	plan keysetPlan
}

// OrderKey is one column of a KeysetPlan's sort.
type OrderKey struct {
	// Column is the column as the allowlist declares it, qualified with its
	// Table when one is set.
	Column string
	Desc   bool
}

// PlanKeyset resolves req the way Keyset does, without a database.
//
// T is the type the caller scans rows into. Sort columns are located on it by
// GORM's default naming and `gorm:"column:..."` tags, and must not be
// nullable, exactly as for Keyset; a handle opened with a custom
// NamingStrategy may name columns differently.
func PlanKeyset[T any](p *Paginator, req Request) (KeysetPlan[T], error) {
	if p == nil {
		return KeysetPlan[T]{}, errf(CodeConfig, "", "PlanKeyset needs a Paginator")
	}
	plan, err := planKeyset(p, req, func(keys []sortKey) ([]resolvedKey, error) {
		var dest T
		s, err := model.ParseDefault(&dest)
		if err != nil {
			return nil, wrapf(CodeConfig, "", err, "cannot read the schema of the model being paginated")
		}
		return bindSchema(s, keys, "", true)
	})
	if err != nil {
		return KeysetPlan[T]{}, err
	}

	flip := plan.flip()
	order := make([]OrderKey, len(plan.bound))
	for i, k := range plan.bound {
		order[i] = OrderKey{Column: k.qualified(), Desc: k.desc != flip}
	}
	return KeysetPlan[T]{
		Order: order,
		Seek:  append([]any(nil), plan.seek...),
		Fetch: plan.limit + 1,
		plan:  plan,
	}, nil
}

// OrderBy renders Order as the list that follows ORDER BY, for example
// "checked_at DESC, region DESC". Column names come from the allowlist and are
// emitted as declared, without quoting.
func (k KeysetPlan[T]) OrderBy() string {
	terms := make([]string, len(k.plan.bound))
	for i, key := range k.plan.bound {
		dir := " ASC"
		if key.desc != k.plan.flip() {
			dir = " DESC"
		}
		terms[i] = key.qualified() + dir
	}
	return strings.Join(terms, ", ")
}

// Where renders the predicate that skips everything up to and including the
// cursor's row, to be ANDed with the caller's own conditions. It is a
// row-value comparison such as "(checked_at, region) < (?, ?)" when every key
// runs the same way, and an OR-chain otherwise. On the first page it returns
// "" and no arguments.
//
// param renders the placeholder and the argument for one seek value, for a
// driver that needs a value bound differently than as a plain "?"; nil means
// "?" and the value itself.
func (k KeysetPlan[T]) Where(param func(v any) (string, any)) (string, []any) {
	if k.plan.seek == nil {
		return "", nil
	}
	columns := make([]string, len(k.plan.bound))
	for i, key := range k.plan.bound {
		columns[i] = key.qualified()
	}
	return seekSQL(columns, k.plan.bound, k.plan.seek, k.plan.flip(), param)
}

// Page builds the response from the rows the query returned, in the order it
// returned them, with the same cursors and Meta Keyset would produce. It
// reorders rows in place when paging backward.
//
// Cursors encode values as the rows hold them, and a time.Time keeps its
// zone's offset: rows scanned in another location than Keyset's rows give
// cursors that page identically but differ in bytes.
func (k KeysetPlan[T]) Page(rows []T) (Page[T], error) {
	if k.plan.keys == nil {
		return Page[T]{}, errf(CodeConfig, "", "KeysetPlan must come from PlanKeyset")
	}
	return pageOf(k.plan, rows)
}
