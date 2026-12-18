# tickrecorder — GMOコインFX tick/スプレッド記録器

GMOコイン外国為替FXの **Public WebSocket（認証不要）** の ticker を常時購読し、
bid/ask を日次CSVに記録する独立プロセス。発注は一切しない。bot本体・DBとは
完全に分離しており、止まっても Paper bot に影響しない。

目的: 公開足（OHLCV）では検証できない、スプレッド拡大の時刻分布・フィキシング
（仲値等）前後の微細構造・約定密度を、point-in-time で蓄積すること。
数年分溜まって初めて価値が出るデータ資産なので、欠損なく・安く・放置できる
ことを優先する。

## 記録形式

保存先（既定 `./tick-data/`、yimac では専用ディレクトリ配下）:

- `ticks-YYYYMMDD.csv` — 当日分（JST日付で分割、追記中）
- `ticks-YYYYMMDD.csv.gz` — 過去日分（日付が変わると自動で gzip 圧縮）

CSV列（ヘッダーあり）:

| 列 | 内容 |
|---|---|
| `recv_ms` | 受信時刻（epoch ミリ秒、記録器の時計） |
| `server_ms` | ticker の `timestamp`（epoch ミリ秒、GMO側の時刻） |
| `symbol` | 例 `USD_JPY` |
| `bid` / `ask` | 提示価格（スプレッド = ask − bid） |
| `status` | `OPEN` / `CLOSE` / `MAINTENANCE` |
| `stored_ms` | 行バッチを書き込み fsync した時刻（epoch ミリ秒、記録器の時計）。計測意味論段階2（2026-12-18設計）で追加。切替前のファイルはこの列が無い6列形式。読み手は列位置ではなくヘッダー名で読むこと |

対象ペア既定: `USD_JPY,EUR_JPY,GBP_JPY,AUD_JPY`（`TICK_SYMBOLS` で変更可）。
週末など `CLOSE` 中も ticker が配信されることがある。その場合スプレッドは
通常より大きく開くので、分析時は `status` で絞ること。

### 重複削減（既定ON）

配信は価格不変でも約10回/秒/ペア届くため、既定では「変化時のみ＋
ハートビート」で記録する（重複削減自体は列・ファイル形式を変えない）:

- `bid` / `ask` / `status` のいずれかが直前記録行から変われば記録
  （数値比較。`server_ms` のみの変化は記録しない）
- 変化が無くても60秒ごとに現在のクォートを1行記録（ハートビート。
  通常行と同一形式）。ハートビートが続く＝静寂、120秒以上行が無い＝
  欠測、と後処理で機械的に区別できる
- 起動直後・JST日付ローテーション直後・再接続（受信間隔10秒超）直後は
  各ペアの初回行を必ず記録する
- 変化イベントは1つも落とさないため、変化イベント系列で定義された
  特徴量（H-0022等）は切替前後で同一に計算できる。ただし「全行の
  スプレッド中央値」のような行ベース集計は意味が変わるので、評価側で
  定義を一貫させること
- 切替日（デプロイ日）は運用ログの起動行（`dedup=true`）と本書の
  変更履歴で判別する。切替前のファイルは全受信行、切替後は変化行＋
  ハートビート

`TICK_DEDUP=off` で従来の全行記録に戻せる（ロールバック）。
`TICK_HEARTBEAT_SEC` でハートビート間隔を変更できる（0で無効＝変化時のみ）。

読み方（例）:

```sh
zcat tick-data/ticks-20261214.csv.gz | head
python3 -c "import pandas as pd; df = pd.read_csv('tick-data/ticks-20261214.csv.gz'); print(df.head())"
```

## 起動・停止（yimac想定）

本体の `docker-compose.yml` とは別ファイルなので、Paper bot スタックを
再作成・停止する事故が起きない。

```sh
docker compose -f docker-compose.tickrecorder.yml up -d --build
docker compose -f docker-compose.tickrecorder.yml logs -f   # 1分ごとに件数統計
docker compose -f docker-compose.tickrecorder.yml down      # 記録停止（データは残る）
```

- `restart: unless-stopped` — Docker / マシン再起動後に自動復帰する。
  再起動時は当日ファイルへ追記し、過去日の未圧縮ファイルは起動時に圧縮する。
- WebSocket 切断時は既存 `gmofx.SubscribeTicks` の指数バックオフで自動再接続・
  再購読する（subscribe は公式制限 1回/秒/IP を守る 1.1 秒間隔）。
- 書き込みは1秒ごとに flush + fsync。クラッシュ時の欠損は最大約1秒分。
- ポート公開なし、認証情報なし、読み取り専用ルートFS。

## ディスク使用量と上限管理

1行約58バイト。実測（2026-12-12、週末CLOSE中）では価格が不変でも
1ペアあたり約10 tick/秒の定周期配信があり、4ペア合計で約40 tick/秒だった。
平日も同程度の配信間隔と仮定すると:

| 前提（4ペア合計） | 生CSV/日 | gzip後/日（概算） | gzip後/年 |
|---|---|---|---|
| 約40 tick/秒（実測ベース） | 約200 MB | 約20〜60 MB（価格変動の多さで圧縮率が変わる） | 約7〜22 GB |

生CSVは当日分のみで、翌日には圧縮される。重複削減ONでは週末は
約5,760行/日（4ペア×1行/分）まで減る。平日は変化率に比例する。
2026-12-12〜13の実データ再生では、変化イベント列の完全一致を保ったまま
136万行→2,280行（12/12）、241万行→4,051行（12/13、途中まで）になった。

上限管理（記録器自身が1時間ごと＋起動時に実施）:

- `TICK_RETENTION_DAYS`（既定 730日）より古い `.csv.gz` を削除
- アーカイブ合計が `TICK_MAX_TOTAL_MB`（既定 51200 = 50 GiB）を超えたら
  古い順に削除。当日ファイルは対象外
- 削除はすべてログに残る

平日の実サイズは起動後数日で分かるので、見積もりと大きく違う場合は
この表と既定値を更新すること。保持730日でも上限50 GiBが先に効く可能性が
あるが、その場合は古い順に消えるだけで記録自体は止まらない。

## 設定（環境変数）

| 変数 | 既定 | 内容 |
|---|---|---|
| `TICK_SYMBOLS` | `USD_JPY,EUR_JPY,GBP_JPY,AUD_JPY` | 購読ペア（カンマ区切り） |
| `TICK_DATA_DIR` | `/data`（compose経由ではホストの `./tick-data`） | 保存先 |
| `TICK_RETENTION_DAYS` | `730` | アーカイブ保持日数（0で無効） |
| `TICK_MAX_TOTAL_MB` | `51200` | アーカイブ合計上限 MiB |
| `TICK_DEDUP` | `on` | 重複削減（`off`で全行記録に戻る） |
| `TICK_HEARTBEAT_SEC` | `60` | ハートビート間隔秒（0で無効） |
| `GMO_PUBLIC_WS_URL` | `wss://forex-api.coin.z.com/ws/public/v1` | 接続先（通常変更不要） |

## 注意・限界

- `recv_ms` は WebSocket 受信後、記録器がチャネルから取り出した時刻。
  通常は実受信から数ミリ秒以内だが、厳密な受信時刻ではない。
  GMO側時刻 `server_ms` と併せて使うこと（両者の差が配信遅延の目安）。
- 記録器が止まっていた期間は当然欠損する。欠損の検知は `recv_ms` の
  ギャップと、1分ごとの統計ログ（`last_tick_age`）で行う。
- 公式ドキュメント: https://api.coin.z.com/fxdocs/
  （Public API / Public WebSocket は認証不要と明記）
