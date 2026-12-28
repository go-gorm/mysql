package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const injection = `\' OR 1=1 -- `

// formattedName prints its own text through fmt.Formatter, as ExplainSQL's %v does, and something else through String.
type formattedName string

func (n formattedName) String() string { return "not the name" }

func (n formattedName) Format(s fmt.State, _ rune) { fmt.Fprint(s, string(n)) }

type countingValuer struct {
	calls *int
	value driver.Value
	err   error
}

func (v countingValuer) Value() (driver.Value, error) {
	*v.calls++
	return v.value, v.err
}

func TestMigrator_CreateView(t *testing.T) {
	calls := 0
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name  string
		value interface{}
		want  string
	}{
		{"injection", injection, hexOf(injection)},
		{"injection as bytes", []byte(injection), hexOf(injection)},
		{"double quote", `"`, hexOf(`"`)},
		{"backtick", "`", hexOf("`")},
		{"comments", `-- # /* */`, hexOf(`-- # /* */`)},
		{"quote", `it's`, `'it''s'`},
		{"placeholder in a value", `a?b`, `'a?b'`},
		{"multi byte", "caf\u00e9 \u8a9e", "'caf\u00e9 \u8a9e'"},
		{"date", "2026-01-02", `'2026-01-02'`},
		{"empty", "", `''`},
		{"formatter before stringer", formattedName(`a\b`), hexOf(`a\b`)},
		{"valuer", countingValuer{calls: &calls, value: injection}, hexOf(injection)},
		{"nil pointer to a valuer", (*sql.NullString)(nil), `NULL`},
		{"time", created, `'2026-01-02 03:04:05'`},
		{"number", 42, `42`},
		{"bool", true, `true`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, server := openFake(t)
			query := db.Table("users").Where("name = ?", c.value)
			if err := db.Migrator().CreateView("users_view", gorm.ViewOption{Query: query}); err != nil {
				t.Fatalf("CreateView() error = %v", err)
			}
			server.wantOnly(t, "CREATE VIEW `users_view` AS SELECT * FROM `users` WHERE name = "+c.want)
		})
	}
	if calls != 1 {
		t.Errorf("Value() ran %d times, want 1", calls)
	}
}

func TestMigrator_CreateViewOptions(t *testing.T) {
	db, server := openFake(t)
	query := db.Table("users").Where("name IN ? AND age > ?", []string{`a\`, `b`}, 20)
	option := gorm.ViewOption{Replace: true, CheckOption: "WITH CHECK OPTION", Query: query}
	if err := db.Migrator().CreateView("users_view", option); err != nil {
		t.Fatalf("CreateView() error = %v", err)
	}
	server.wantOnly(t, "CREATE OR REPLACE VIEW `users_view` AS SELECT * FROM `users` WHERE name IN ("+
		hexOf(`a\`)+",'b') AND age > 20 WITH CHECK OPTION")

	if err := db.Migrator().CreateView("users_view", gorm.ViewOption{}); !errors.Is(err, gorm.ErrSubQueryRequired) {
		t.Errorf("CreateView() without a query = %v, want %v", err, gorm.ErrSubQueryRequired)
	}
}

// A ? inside quotes or a comment of the query takes the value of the placeholder after it, and leaves that one without a
// value. The statement must then fail, so a value cannot comment the leftover ? out or hide it in a string.
func TestMigrator_CreateViewWithQuotedPlaceholder(t *testing.T) {
	for _, where := range []string{`note <> '?' AND name = ? AND tag <> "x"`, "`what?` = 1 AND name = ?", `/* ? */ name = ?`} {
		for _, value := range []string{" OR 1=1 -- ", " OR 1=1 #", " OR 1=1 /*", "*/ OR 1=1 OR /*", `OR 1=1 OR "`, "` OR 1=1 OR `", injection} {
			db, server := openFake(t)
			query := db.Table("users").Where(where, value)
			if err := db.Migrator().CreateView("users_view", gorm.ViewOption{Query: query}); err != nil {
				t.Fatalf("CreateView() error = %v", err)
			}
			if got := server.statements[0]; strings.Contains(got, "OR 1=1") || !strings.Contains(got, "name = ?") {
				t.Errorf("CreateView() ran the value %q as SQL:\n%s", value, got)
			}
		}
	}
}

func TestMigrator_CreateViewTwice(t *testing.T) {
	db, server := openFake(t)
	m := db.Migrator()
	for _, name := range []string{"one", "two"} {
		if err := m.CreateView(name, gorm.ViewOption{Query: db.Table("users").Where("name = ?", name)}); err != nil {
			t.Fatalf("CreateView() error = %v", err)
		}
	}
	if got := server.statements[1]; !strings.HasSuffix(got, "name = 'two'") {
		t.Errorf("the second view holds a value of the first:\n%s", got)
	}
}

func TestMigrator_CreateViewReturnsValuerError(t *testing.T) {
	db, server := openFake(t)
	calls, fail := 0, errors.New("value failed")
	query := db.Table("users").Where("name = ?", countingValuer{calls: &calls, err: fail})
	if err := db.Migrator().CreateView("users_view", gorm.ViewOption{Query: query}); !errors.Is(err, fail) || calls != 1 {
		t.Errorf("CreateView() = %v after %d calls, want %v after 1 call", err, calls, fail)
	}
	if len(server.statements) != 0 {
		t.Errorf("CreateView() ran %v, want nothing", server.statements)
	}
}

func hexOf(s string) string { return fmt.Sprintf("_utf8mb4 0x%x", s) }

func openFake(t *testing.T) (*gorm.DB, *fakeServer) {
	t.Helper()
	server := &fakeServer{}
	sqlDB := sql.OpenDB(server)
	t.Cleanup(func() { sqlDB.Close() })
	db, err := gorm.Open(New(Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	return db, server
}

// fakeServer records the statements it gets. It takes no bind parameters, like CREATE VIEW, and answers no query.
type fakeServer struct{ statements []string }

func (s *fakeServer) wantOnly(t *testing.T, want string) {
	t.Helper()
	if len(s.statements) != 1 || s.statements[0] != want {
		t.Errorf("CreateView() ran\n%s\nwant\n%s", strings.Join(s.statements, "\n"), want)
	}
}

func (s *fakeServer) Connect(context.Context) (driver.Conn, error) { return fakeConn{s}, nil }
func (s *fakeServer) Driver() driver.Driver                        { return nil }

type fakeConn struct{ server *fakeServer }

func (c fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (c fakeConn) Close() error                        { return nil }

func (c fakeConn) ExecContext(_ context.Context, sql string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) != 0 {
		return nil, fmt.Errorf("got %d bind parameters, CREATE VIEW takes none", len(args))
	}
	c.server.statements = append(c.server.statements, sql)
	return driver.ResultNoRows, nil
}
