package gw_gorm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// openPostgresDB は、GOUTIL_TEST_POSTGRES_DSN の PostgreSQL に、テストごとの新しいデータベースを作ってつなぐ。
// 接続先が無ければ失敗させる(飛ばすと、PostgreSQL の書き込みの契約を確かめないまま通る)。
// 例: docker run -d --name goutil-pg -e POSTGRES_PASSWORD=pg -p 54329:5432 postgres:18
//
//	GOUTIL_TEST_POSTGRES_DSN='postgres://postgres:pg@127.0.0.1:54329/postgres?sslmode=disable'
func openPostgresDB(t *testing.T, conns int) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("GOUTIL_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Fatal("GOUTIL_TEST_POSTGRES_DSN is required (a PostgreSQL to create test databases in)")
	}
	admin, err := gorm.Open(postgres.Open(dsn), DefaultConfig(false))
	if err != nil {
		t.Fatal(err)
	}
	adminSQL, _ := admin.DB()
	t.Cleanup(func() { _ = adminSQL.Close() })
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	name := "goutil_test_" + hex.EncodeToString(suffix)
	if err := admin.Exec("CREATE DATABASE " + name).Error; err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(postgres.Open(withDatabase(dsn, name)), DefaultConfig(false))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(conns)
	t.Cleanup(func() {
		_ = sqlDB.Close()
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
	})
	return db
}

// withDatabase は、URL の形の DSN のデータベースの名前を替える
func withDatabase(dsn, name string) string {
	head, query, _ := strings.Cut(dsn, "?")
	i := strings.LastIndex(head, "/")
	out := head[:i+1] + name
	if query != "" {
		out += "?" + query
	}
	return out
}

type pgCounter struct {
	ID uint `gorm:"primaryKey"`
	N  int
}

// 読んでから書く処理を並べて流しても、全ての加算が残る(SERIALIZABLE と、ぶつかった時のやり直し)
func TestPostgresReadThenWriteKeepsEveryIncrement(t *testing.T) {
	const workers, perWorker = 8, 10
	db := openPostgresDB(t, workers)
	if err := db.AutoMigrate(&pgCounter{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&pgCounter{ID: 1}).Error; err != nil {
		t.Fatal(err)
	}
	opts := WriteTxOptions{MaxAttempts: 50, BaseBackoff: time.Millisecond, MaxBackoff: 20 * time.Millisecond}
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				errs <- WriteTransactionWithOptions(db, opts, func(tx *gorm.DB) error {
					var c pgCounter
					if err := tx.First(&c, 1).Error; err != nil {
						return err
					}
					return tx.Model(&pgCounter{}).Where("id = ?", 1).Update("n", c.N+1).Error
				})
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var c pgCounter
	if err := db.First(&c, 1).Error; err != nil {
		t.Fatal(err)
	}
	if c.N != workers*perWorker {
		t.Fatalf("n = %d, want %d (an increment was lost)", c.N, workers*perWorker)
	}
}

// 2 つの transaction が逆の順で行をロックしてぶつかっても(deadlock か直列化の失敗)、やり直して両方が終わる
func TestPostgresRetriesAConflictBetweenTwoTransactions(t *testing.T) {
	db := openPostgresDB(t, 4)
	if err := db.AutoMigrate(&pgCounter{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create([]pgCounter{{ID: 1}, {ID: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	opts := WriteTxOptions{MaxAttempts: 10, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}
	var once1, once2 sync.Once
	firstLocked := make(chan struct{}, 2)
	bothLocked := make(chan struct{})
	go func() {
		<-firstLocked
		<-firstLocked
		close(bothLocked)
	}()
	run := func(first, second uint, once *sync.Once) error {
		attempts := 0
		err := WriteTransactionWithOptions(db, opts, func(tx *gorm.DB) error {
			attempts++
			if err := tx.Model(&pgCounter{}).Where("id = ?", first).UpdateColumn("n", gorm.Expr("n + 1")).Error; err != nil {
				return err
			}
			var waitErr error
			once.Do(func() {
				firstLocked <- struct{}{}
				select {
				case <-bothLocked:
				case <-time.After(5 * time.Second):
					waitErr = errors.New("the other transaction never took its first lock")
				}
			})
			if waitErr != nil {
				return waitErr
			}
			return tx.Model(&pgCounter{}).Where("id = ?", second).UpdateColumn("n", gorm.Expr("n + 1")).Error
		})
		if err == nil && attempts < 1 {
			return errors.New("not run")
		}
		return err
	}
	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() { defer wg.Done(); errA = run(1, 2, &once1) }()
	go func() { defer wg.Done(); errB = run(2, 1, &once2) }()
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("both transactions finish after a retry: %v / %v", errA, errB)
	}
	var rows []pgCounter
	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows[0].N != 2 || rows[1].N != 2 {
		t.Fatalf("rows = %+v, want both incremented twice", rows)
	}
}

type pgUnique struct {
	ID   uint   `gorm:"primaryKey"`
	Code string `gorm:"uniqueIndex"`
}

// やり直しても通らない誤り(一意の制約の違反)は、やり直さずに返し、取り消す
func TestPostgresDoesNotRetryOtherErrors(t *testing.T) {
	db := openPostgresDB(t, 2)
	if err := db.AutoMigrate(&pgUnique{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&pgUnique{Code: "a"}).Error; err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := WriteTransaction(db, func(tx *gorm.DB) error {
		calls++
		if err := tx.Create(&pgUnique{Code: "b"}).Error; err != nil {
			return err
		}
		return tx.Create(&pgUnique{Code: "a"}).Error
	})
	if err == nil || calls != 1 {
		t.Fatalf("want one attempt and the unique violation, err=%v calls=%d", err, calls)
	}
	var n int64
	db.Model(&pgUnique{}).Count(&n)
	if n != 1 {
		t.Fatalf("rows = %d, want the first transaction's insert rolled back", n)
	}
}

// 中で WriteTransaction を重ねると SAVEPOINT になり、内側の取り消しは外側を消さない
func TestPostgresNestedTransactionIsASavepoint(t *testing.T) {
	db := openPostgresDB(t, 2)
	if err := db.AutoMigrate(&pgUnique{}); err != nil {
		t.Fatal(err)
	}
	inner := errors.New("inner")
	err := WriteTransaction(db, func(tx *gorm.DB) error {
		if err := tx.Create(&pgUnique{Code: "outer"}).Error; err != nil {
			return err
		}
		if err := WriteTransaction(tx, func(tx2 *gorm.DB) error {
			if err := tx2.Create(&pgUnique{Code: "inner"}).Error; err != nil {
				return err
			}
			return inner
		}); !errors.Is(err, inner) {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	db.Model(&pgUnique{}).Order("code").Pluck("code", &codes)
	if len(codes) != 1 || codes[0] != "outer" {
		t.Fatalf("codes = %v, want only the outer insert", codes)
	}
}

type sqlStateError struct{ code, msg string }

func (e sqlStateError) Error() string    { return e.msg }
func (e sqlStateError) SQLState() string { return e.code }

// PostgreSQL では SQLSTATE だけで見分ける。文面が SQLite のロック待ちに似ていても、40001・40P01 でなければやり直さない
func TestPostgresRetriesOnlyBySQLState(t *testing.T) {
	for code, want := range map[string]bool{"40001": true, "40P01": true, "23505": false, "42P01": false} {
		if got := isPostgresRetryable(sqlStateError{code: code, msg: "x"}); got != want {
			t.Errorf("%s: retryable = %v, want %v", code, got, want)
		}
	}
	if !isPostgresRetryable(errors.Join(context.Canceled, sqlStateError{code: "40001"})) {
		t.Error("a wrapped serialization failure is retryable")
	}
	opts := WriteTxOptions{MaxAttempts: 4, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	calls := 0
	lookalike := sqlStateError{code: "23505", msg: "duplicate key: database is locked, transaction timed out"}
	if err := retryWriteWhen(context.Background(), opts, isPostgresRetryable, func() error {
		calls++
		return lookalike
	}); err == nil || calls != 1 {
		t.Fatalf("an error that only reads like a SQLite lock is returned once, calls=%d", calls)
	}
}

// 両方の fn が nil を返し、COMMIT だけが直列化の失敗(40001)になっても、やり直して両方の書き込みが残る。
// 2 つの transaction が互いの読んだ行を書く(write skew)と、SERIALIZABLE は後から COMMIT した方を失敗させる
func TestPostgresRetriesASerializationFailureAtCommit(t *testing.T) {
	db := openPostgresDB(t, 4)
	if err := db.AutoMigrate(&pgCounter{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create([]pgCounter{{ID: 1}, {ID: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	opts := WriteTxOptions{MaxAttempts: 10, BaseBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond}
	var mu sync.Mutex
	nilReturns := 0
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	go func() {
		<-ready
		<-ready
		close(release)
	}()
	run := func(id uint, once *sync.Once) error {
		return WriteTransactionWithOptions(db, opts, func(tx *gorm.DB) error {
			var sum int
			if err := tx.Model(&pgCounter{}).Select("COALESCE(SUM(n), 0)").Scan(&sum).Error; err != nil {
				return err
			}
			if err := tx.Model(&pgCounter{}).Where("id = ?", id).Update("n", sum+1).Error; err != nil {
				return err
			}
			var waitErr error
			once.Do(func() {
				ready <- struct{}{}
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					waitErr = errors.New("the other transaction never reached its commit")
				}
			})
			if waitErr != nil {
				return waitErr
			}
			mu.Lock()
			nilReturns++
			mu.Unlock()
			return nil
		})
	}
	var once1, once2 sync.Once
	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() { defer wg.Done(); errA = run(1, &once1) }()
	go func() { defer wg.Done(); errB = run(2, &once2) }()
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("both finish: %v / %v", errA, errB)
	}
	if nilReturns != 3 {
		t.Fatalf("fn returned nil %d times, want 3 (one COMMIT failed and was retried)", nilReturns)
	}
	var rows []pgCounter
	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows[0].N+rows[1].N != 3 {
		t.Fatalf("rows = %+v, want the retried write to see the first one (1 and 2)", rows)
	}
}

// 読み取り専用のセッションでの書き込み(25006)は、やり直さずに 1 回で返す
func TestPostgresReadOnlySessionFailsOnce(t *testing.T) {
	db := openPostgresDB(t, 1)
	if err := db.AutoMigrate(&pgUnique{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY").Error; err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := WriteTransaction(db, func(tx *gorm.DB) error {
		calls++
		return tx.Create(&pgUnique{Code: "x"}).Error
	})
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) || coded.SQLState() != "25006" || calls != 1 {
		t.Fatalf("want 25006 once, err=%v calls=%d", err, calls)
	}
}

// UseWriteRetry のやり直しの設定は、PostgreSQL の WriteTransaction にも効く(1 回だけにすると、COMMIT の失敗を返す)
func TestPostgresUseWriteRetrySettingsApply(t *testing.T) {
	db := openPostgresDB(t, 4)
	if err := UseWriteRetry(db, WriteRetryOptions{Retry: WriteTxOptions{MaxAttempts: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&pgCounter{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create([]pgCounter{{ID: 1}, {ID: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	go func() {
		<-ready
		<-ready
		close(release)
	}()
	run := func(id uint) error {
		return WriteTransaction(db, func(tx *gorm.DB) error {
			var sum int
			if err := tx.Model(&pgCounter{}).Select("COALESCE(SUM(n), 0)").Scan(&sum).Error; err != nil {
				return err
			}
			if err := tx.Model(&pgCounter{}).Where("id = ?", id).Update("n", sum+1).Error; err != nil {
				return err
			}
			ready <- struct{}{}
			select {
			case <-release:
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("the other transaction never reached its commit")
			}
		})
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = run(1) }()
	go func() { defer wg.Done(); errs[1] = run(2) }()
	wg.Wait()
	failed := 0
	for _, err := range errs {
		if isPostgresRetryable(err) {
			failed++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if failed != 1 {
		t.Fatalf("with MaxAttempts 1, one COMMIT fails without a retry: %v", errs)
	}
}
