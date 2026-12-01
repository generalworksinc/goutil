# gw_gorm — GORM 共通ユーティリティ

generalworks 標準の GORM 設定・ベースモデル・マルチテナントガード・クエリヘルパーを提供する。
DB ドライバ（Dialector）と DSN の組み立てはアプリ側の責務であり、**このパッケージは特定の DB に依存しない**。

実運用の設計・規約の全体像は Go API テンプレート（generalworks-template-go-api-project）の
`src/docs/orm.md` / `src/docs/authorization.md` を参照。

## DefaultConfig / ReCreateTable

```go
db, err := gorm.Open(postgres.Open(dsn), gw_gorm.DefaultConfig(debug))
```

- テーブル名は単数形 snake_case（`SingularTable: true`。`TableName()` の実装は不要）
- FK 制約を DDL に含めない（データを pure に保つ方針。リレーションはタグの論理 FK で扱う）
- タイムスタンプは UTC。debug 時のみ SQL ログ出力
- `ReCreateTable(db, models...)` は開発・デモ用の破壊的な DROP → AutoMigrate

## ベースモデル

`BaseModel` / `BaseModelLogicalDel`（gorm.DeletedAt）/ `BaseModelByManualId`（±LogicalDel）/
`BaseModelSimple` と、それぞれの Ulid 版（時刻ソート可能な ULID を BeforeCreate で自動採番）。
UUID/ULID は **Id が空のときだけ** BeforeCreate フックで自動セットされる。

**`BaseModelByManualId` は Id を含まない**（CreatedAt/UpdatedAt のみ）。「Id はモデル側が自前定義する」
バリエーション。使い分けの目安:
- ID を必ず明示セットする運用でも、通常は `BaseModel`（自動採番は Id が空のときだけの no-op）で足りる
- Id のセット忘れを「ランダム UUID で黙って埋まる」のではなく「空PKエラーで即検出」したい特殊なモデルや、
  Id の型・タグを変えたいモデルだけ `BaseModelByManualId` + 自前 Id 定義を使う

## テナントガード

対象モデルは**マーカーインターフェース**（中身のない宣言メソッド1行）で明示する:

| マーカー | 対象 | 自動注入される条件 |
| --- | --- | --- |
| `TenantScoped()` | tenant 境界で分離するテーブル | `tenant_id = ?` / `IN (TenantIds)` |
| `OrgScoped()` | organization 可視範囲で絞るテーブル | `organization_id IN (OrgIds)` |
| `OrgSelfScoped()` | organization テーブル自身 | 主キー `IN (OrgIds)` |

```go
gw_gorm.UseTenantGuard(db)                          // 起動時に1回登録
scoped := gw_gorm.ApplyScope(db, &gw_gorm.Scope{...}) // リクエスト毎にスコープを載せる（返り値は再利用可能な起点）
```

- `Scope{TenantIds, OrgIds, AllTenants}`。`AllTenants` はシステム管理者用の全条件スキップ（BYPASSRLS 相当）
- スコープ未設定でガード対象モデルに触ると `tenant scope is required` で**拒否される（fail-closed）**
- Create は TenantIds が1件なら tenant_id を自動セット。複数/AllTenants は明示必須。organization_id はスコープ内検証
- Update は対象行をScopeで絞り、tenant_id / organization_idの変更先もScope内であることを検証
- 条件なしUpdate/Deleteは、Guardが条件を追加してもGORMの`ErrMissingWhereClause`で拒否
- `BypassTenantGuard(db)` はスコープ解決・シード・管理バッチ等の明示的なガード除外（使用箇所は grep で監査可能に保つ）
- `ApplyScope`と`BypassTenantGuard`は後勝ち。最後に呼んだ設定を最終状態とする
- `Raw()` / `Exec()`の生SQLと、Schemaを持たない`Table()` + map/primitive結果はコールバックによるGuard対象外
- `AssertScopedModels(exceptions, models...)` を起動時に呼ぶと「tenant_id カラムがあるのにマーカー未実装」を検出できる（マーカー付け忘れ対策）

## contextとtransactionへのScope伝搬

HTTP middlewareなどで確定したScopeをrepositoryまで伝搬する場合は、Scopeを個別引数にせずcontextへ保存できる。

```go
ctx = gw_gorm.WithScopeContext(ctx, &gw_gorm.Scope{
    TenantIds: []string{"tenant-a"},
    OrgIds:    []string{"org-a"},
})

db := defaultDB.WithContext(ctx)
err := db.Transaction(func(tx *gorm.DB) error {
    return tx.Create(&row).Error
})
```

- `WithScopeContext` はScopeを複製して保存し、外部からのslice変更による認可範囲の変化を防ぐ。取得処理はTenant Guard内部に限定する
- HTTP middlewareでは、Web frameworkが提供するcontextのsetterと`WithScopeContext`を組み合わせる。例えば`gw_web.WebCtx`では`c.SetContext(WithScopeContext(c.Context(), scope))`とする
- `gw_gorm`は特定のWeb frameworkへ依存しないため、FiberからEchoなどへ変更してもScopeの保存・Tenant Guardは変更不要
- Scopeの保存場所は `context.Context` の1箇所だけで、Tenant GuardはGORMの `Statement.Context` から取得する
- 明示DBと既定DBの選択はアプリケーション側の責務。transactionなどの明示DBにはcontextを再設定しない
- transaction wrapperが必要ならアプリケーション側に置き、既定DBへcontextを設定して`Transaction`を呼ぶ
- Scopeを使わないアプリはマーカーを実装せず、Tenantだけを使うアプリは `TenantScoped()` と `TenantIds` だけを利用できる
- `Raw()` / `Exec()` / Schemaなし`Table()`はtransaction内でもTenant Guard対象外なので、利用箇所をgrep・レビューで監査する

## FindOne — 「不在はエラーではない」検索

`First` は 0 件を `ErrRecordNotFound`（合成エラー）にするため、不在があり得る検索では
毎回 `errors.Is` の3分岐が必要になる。`FindOne` は不在を `(nil, nil)` で返し、
**エラーが返るのは接続断・制約違反・スコープ未設定などの予期しない異常だけ**になる。

```go
user, err := gw_gorm.FindOne[models.User](db.Where("email = ?", email))
if err != nil {
    return nil, err // 予期せぬエラーのみ
}
if user == nil {
    return nil, nil // 不在（正常系の分岐）
}
```

使い分け: **不在があり得る検索は `FindOne`、存在しなければバグという検索は `First`**。

## WriteTransaction — 書き込みトランザクション(SQLite 系と PostgreSQL)

```go
err := gw_gorm.WriteTransaction(db.WithContext(ctx), func(tx *gorm.DB) error {
    // 読んでから書く処理をそのまま書く
    return tx.Save(&row).Error
})
```

SQLite 系(ローカル SQLite / Turso libsql。dialect 名が `sqlite`)では、素の `BEGIN`(DEFERRED)で始めた
トランザクションが「読んでから書く」ときに書き込みロックへ昇格する瞬間、他の書き込みと衝突すると待たずに
`SQLITE_BUSY`(`database is locked`)で失敗する。`WriteTransaction` は次の挙動でこれを吸収する。

- SQLite 系では `BEGIN IMMEDIATE` で開始し、最初から書き込みロックを取る
- それでも `database is locked` になった場合は、バックオフ(既定 25ms → 最大 500ms、ジッタ付き)を挟んで
  **トランザクション全体を** 最大 6 回やり直す(`WriteTransactionWithOptions` で変更可)
- PostgreSQL(dialect 名が `postgres`)では SERIALIZABLE で開始する。SQLite の「書き込みは同時に 1 本」と同じく、
  読んでから書く処理が、間に入った他の書き込みを上書きしない。直列化の失敗(SQLSTATE `40001`)と deadlock(`40P01`)は、
  COMMIT の時を含めて、同じバックオフでトランザクション全体をやり直す。やり直すかはエラーの `SQLState()` だけで見分ける
  (callback の中で `%v` などでエラーを包むと見分けられなくなるので、`%w` か `errors.Join` で包む)
- PostgreSQL では、トランザクションの中で 1 文が失敗すると、以後の SQL は全て失敗する(`25P02`)。SQLite のように
  エラーを捨てて続けることはできない(在るか分からない行は `FindOne`、重なりうる挿入は `ON CONFLICT` を使う)
- それ以外(MySQL など)と、既にトランザクション中の `db` を渡した場合は `db.Transaction` と同じ
  (後者は SAVEPOINT によるネスト)
- callback 内の `tx.Transaction(...)` / `tx.Create` / `tx.Save` などは GORM 標準どおり動く

callback はやり直されることがあるため、**DB 外への副作用(通知送信・ファイル書き込みなど)を入れない**こと。
`IsSQLiteBusyError(err)` / `IsSQLiteDialect(db)` / `IsPostgresDialect(db)` は単体でも使える。

## UseWriteRetry — 衝突のやり直しと Turso の並行書き込み

DB を開いた直後に一度だけ呼ぶ。以後、利用側は書き込みの衝突を意識しなくてよい。

```go
db, _ := gorm.Open(dialector, gw_gorm.DefaultConfig(false))
_ = gw_gorm.UseWriteRetry(db, gw_gorm.WriteRetryOptions{Concurrent: true})
```

- `Concurrent: true` で、DB が Turso Database の MVCC(`PRAGMA journal_mode` が `mvcc`)なら、`WriteTransaction` を
  `BEGIN CONCURRENT` で始め、別々の行への書き込みを並行させる。それ以外の DB(SQLite・libSQL)では無視され、`BEGIN IMMEDIATE` のまま
- `WriteTransaction` は、ロック待ち・衝突(`Write-write conflict`)・libSQL の打ち切り(`Transaction timed out`)で
  失敗したらトランザクション全体をやり直す
- トランザクションの外の 1 文の書き込み(Create / Update / Delete / Exec)も、同じエラーなら操作ごと流し直す。
  `BEGIN CONCURRENT` の途中の行に書くと、1 文の書き込みも衝突することがあるため
- やり直して安全な理由: 衝突・ロック待ちで失敗した書き込みは、DB に何も残さない。衝突した相手の更新を上書きすることもない(DB が衝突を検知して止める)
- 保険: DB がエラーでトランザクションを終わらせた後(Turso の衝突、SQLite のディスク一杯など)は、その後の
  SQL がトランザクションの外で 1 文ずつ確定してしまう。`WriteTransaction` はそれ以後の SQL と COMMIT を止め、ROLLBACK は必ず流す
  (fn がエラーを捨てて続けても、一部だけが残ることはない)。`Raw(...).Scan` / `Rows` / `Row` のエラーを捨てた場合だけは守れないので、fn はエラーを返すこと
- 結果の行を読んだ後に失敗した 1 文の書き込みは流し直さない
- 次のトランザクションは `WriteTransactionWithOptions(db, gw_gorm.WriteTxOptions{Immediate: true}, fn)` で `BEGIN IMMEDIATE` にする
  - DDL(CREATE TABLE、ALTER TABLE など)を流すとき。`BEGIN CONCURRENT` の中では使えない(migration など)
  - 同じ行に書き込みが集中する処理(連番の採番など)。衝突してやり直しを繰り返すより、順番に待つほうが速い
- `Retry` の設定は `WriteTransaction` と 1 文の書き込みの両方に効く。PostgreSQL では `WriteTransaction` だけに効く(トランザクションの外の 1 文の書き込みには、自動のやり直しを付けない)。PostgreSQL では `Concurrent` は無視し、`SkipDefaultTransaction` も変えない
- **fn の約束**: DB の外への副作用を入れない。書き込む値(モデル)は fn の中で作る(DB が取り消しても Go の値は戻らないため)。
  fn の外の変数には、成功した後に結果を入れる
- SQLite 系では、GORM の既定のトランザクションは使わない設定にする(`SkipDefaultTransaction`)。複数の SQL になる書き込みは `WriteTransaction` で包む
