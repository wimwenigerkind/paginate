//go:build integration

package paginate_test

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/wimwenigerkind/paginate"
)

// arrayUUID stands in for the standard library's uuid.UUID, which needs a
// newer Go than this module: an array that encodes as text and is no
// driver.Valuer.
type arrayUUID [16]byte

func (u arrayUUID) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:]), nil
}

func (u *arrayUUID) UnmarshalText(b []byte) error {
	_, err := hex.Decode(u[:], []byte(strings.ReplaceAll(string(b), "-", "")))
	return err
}

func (u *arrayUUID) Scan(v any) error {
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("cannot scan %T", v)
	}
	return u.UnmarshalText([]byte(s))
}

type ArrayKeyed struct {
	ID arrayUUID `gorm:"type:uuid;primaryKey"`
}

func TestPagingOnAnArrayKey(t *testing.T) {
	db, err := gorm.Open(postgres.Open(sharedDSN), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	table := tableNameFor(t)
	if err := db.Table(table).AutoMigrate(&ArrayKeyed{}); err != nil {
		t.Fatal(err)
	}
	for i := byte(1); i <= 5; i++ {
		if err := db.Table(table).Create(&ArrayKeyed{ID: arrayUUID{15: i}}).Error; err != nil {
			t.Fatal(err)
		}
	}

	allow, err := paginate.NewAllowlist(paginate.AllowlistConfig{
		Fields:   map[string][]paginate.Column{"id": {{Name: "id"}}},
		Default:  "-id",
		Tiebreak: paginate.Column{Name: "id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := paginate.New(paginate.Config{Allowlist: allow, DefaultLimit: 2})
	if err != nil {
		t.Fatal(err)
	}

	var got []byte
	req := paginate.Request{}
	for {
		page, err := paginate.Keyset[ArrayKeyed](db.Table(table), p, req)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Data {
			got = append(got, r.ID[15])
		}
		if !page.Meta.HasMore {
			break
		}
		req.Cursor = page.Meta.NextCursor
	}
	if string(got) != string([]byte{5, 4, 3, 2, 1}) {
		t.Errorf("walk = %v, want 5 to 1", got)
	}
}
