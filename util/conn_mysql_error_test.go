package util

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestHideErrorValue(t *testing.T) {
	const (
		duplicate = "Duplicate entry '[hidden]' for key 'users.uk_users_email'"
		column    = "Incorrect integer value: '[hidden]' for column 'n' at row 1"
		bare      = "Truncated incorrect DOUBLE value: '[hidden]'"
	)

	tests := []struct {
		name    string
		number  uint16
		message string
		want    string
	}{
		{"duplicate", 1062, "Duplicate entry 'a@example.com' for key 'users.uk_users_email'", duplicate},
		{"duplicate with a quote", 1062, "Duplicate entry 'o'neil@example.com' for key 'users.uk_users_email'", duplicate},
		{"duplicate with a line break", 1062, "Duplicate entry 'a\nb@example.com' for key 'users.uk_users_email'", duplicate},
		{"duplicate with a key clause", 1062, "Duplicate entry 'a' for key 'b@example.com' for key 'users.uk_users_email'", duplicate},
		{"duplicate with an empty value", 1062, "Duplicate entry '' for key 'users.uk_users_email'", duplicate},
		{"duplicate in an unknown form", 1062, "Duplicate a@example.com", "[hidden]"},
		{"incorrect column value", 1366, "Incorrect integer value: 'a@example.com' for column 'n' at row 1", column},
		{"incorrect column value with a column clause", 1366, "Incorrect integer value: 'a' for column 'b' at row 1' for column 'n' at row 1", column},
		{"incorrect date", 1292, "Incorrect datetime value: 'a\nb' for column 'd' at row 12", "Incorrect datetime value: '[hidden]' for column 'd' at row 12"},
		{"truncated value", 1292, "Truncated incorrect DOUBLE value: '12a@example.com'", bare},
		{"truncated value with a column clause", 1292, "Truncated incorrect DOUBLE value: '12' for column 'a@example.com' at row 1'", bare},
		{"wrong value", 1525, "Incorrect DATETIME value: 'a@example.com'", "Incorrect DATETIME value: '[hidden]'"},
		{"another number", 1146, "Table 'auba.a' doesn't exist", "Table 'auba.a' doesn't exist"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &mysql.MySQLError{Number: tt.number, Message: tt.message}

			hideErrorValue(err)

			if err.Message != tt.want || err.Number != tt.number {
				t.Errorf("Miss match value: want %d %q, got %d %q", tt.number, tt.want, err.Number, err.Message)
			}
		})
	}
}

func TestHideErrorValueIgnoresOtherErrors(t *testing.T) {
	hideErrorValue(nil)

	err := errors.New("Duplicate entry 'a' for key 'b'")
	hideErrorValue(err)
	if err.Error() != "Duplicate entry 'a' for key 'b'" {
		t.Errorf("Miss match value: got %q", err)
	}
}

// TestDBSlowQueryHidesErrorValue checks the error a caller gets from the registered driver.
func TestDBSlowQueryHidesErrorValue(t *testing.T) {
	dialect := fmt.Sprintf("mysql-hidden-values-%d", time.Now().UnixNano()) // -count reruns in one process
	DBSlowQuery(dialect, time.Minute)

	db, err := sql.Open(dialect, "root@tcp("+duplicateEntryServer(t)+")/")
	if err != nil {
		t.Fatalf("Unable to open: %s", err)
	}
	defer db.Close()

	calls := map[string]func(ctx context.Context) error{
		"exec":  func(ctx context.Context) error { _, err := db.ExecContext(ctx, "INSERT"); return err },
		"query": func(ctx context.Context) error { return db.QueryRowContext(ctx, "INSERT").Scan() },
		"prepared exec": func(ctx context.Context) error {
			stmt, err := db.PrepareContext(ctx, "INSERT")
			if err != nil {
				t.Fatalf("Unable to prepare: %s", err)
			}
			defer stmt.Close()
			_, err = stmt.ExecContext(ctx)
			return err
		},
		"prepared query": func(ctx context.Context) error {
			stmt, err := db.PrepareContext(ctx, "INSERT")
			if err != nil {
				t.Fatalf("Unable to prepare: %s", err)
			}
			defer stmt.Close()
			return stmt.QueryRowContext(ctx).Scan()
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call(context.Background())

			var my *mysql.MySQLError
			if !errors.As(err, &my) || my.Number != 1062 {
				t.Fatalf("Miss match value: want error 1062, got %v", err)
			}
			if strings.Contains(err.Error(), "example.com") || !strings.Contains(err.Error(), "users.uk_users_email") {
				t.Errorf("Miss match value: got %q", err)
			}
		})
	}
}

// duplicateEntryServer speaks enough of the MySQL protocol to refuse every statement with error 1062.
func duplicateEntryServer(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Unable to listen: %s", err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go refuseStatements(conn)
		}
	}()

	return l.Addr().String()
}

func refuseStatements(conn net.Conn) {
	defer conn.Close()

	send := func(seq byte, payload string) {
		head := binary.LittleEndian.AppendUint32(nil, uint32(len(payload))) //nolint:gosec // short test payloads
		head[3] = seq
		_, _ = conn.Write(append(head, payload...))
	}
	read := func() []byte {
		head := make([]byte, 4)
		if _, err := io.ReadFull(conn, head); err != nil {
			return nil
		}
		body := make([]byte, int(head[0])|int(head[1])<<8|int(head[2])<<16)
		if _, err := io.ReadFull(conn, body); err != nil {
			return nil
		}
		return body
	}

	const ok = "\x00\x00\x00\x02\x00\x00\x00"
	// protocol 4.1, transactions, secure connection and plugin auth
	send(0, "\x0a8.4.0\x00\x01\x00\x00\x00abcdefgh\x00\x00\xa2\x21\x02\x00\x08\x00\x15"+strings.Repeat("\x00", 10)+"ijklmnopqrst\x00mysql_native_password\x00")
	if read() == nil {
		return
	}
	send(2, ok)

	for {
		body := read()
		if len(body) == 0 {
			return
		}
		switch body[0] {
		case 0x03, 0x17: // COM_QUERY, COM_STMT_EXECUTE
			send(1, "\xff\x26\x04#23000Duplicate entry 'a@example.com' for key 'users.uk_users_email'")
		case 0x16: // COM_STMT_PREPARE
			send(1, "\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
		case 0x19: // COM_STMT_CLOSE has no reply
		default:
			send(1, ok)
		}
	}
}
