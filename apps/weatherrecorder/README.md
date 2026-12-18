# weatherrecorder（H-0023 天気×仲値フロー）

東京の天気を平日 09:40 JST にスナップショットし、追記専用 JSONL
（`weather_log.jsonl`）に記録する常駐記録器。仮説カードは
`research/lab/hypotheses/H-0023-tokyo-weather-nakane.yaml`（+ .md）。

- 主特徴量（定義 v1、カードで事前固定）: 東京地方 06-12時 降水確率
  `pop_06_12_pct`、アメダス東京 直近1時間降水量 `precip_1h_mm`、
  東京地方 警報・注意報 `warning_active`。すべて known_time < 9:55。
- 補助観測（天気コード、3時間降水量、気温、風速、気圧、警報コード）も
  同じ行に残すが、評価に使う場合は新試行として数える（カード参照）。
- 取得失敗は `null` + `missing` 理由で残す。行自体は必ず残る。
- 09:40〜09:55 の窓を逃した日は `day_status: missed` 行を残し、
  後付け補完はしない。当日（JST）以外の日付の行の追記は機械的に拒否する。
- 公示日キー（`date`）で H-0019 予測ログの実績 R と結合できる。
- 計測意味論段階2（2026-12-18設計）で `stored_at`（追記+fsync直前の
  時刻）と `published_at`（気象庁の予報・警報発表時刻のうち新しい方）を
  追加。切替前の行には無い。特徴量の定義は不変（`definition_version` は
  上げない）。

## データ源と規約

出典：気象庁ホームページ（https://www.jma.go.jp/）。気象庁に公式 Web API は
無く、ホームページが読み込む JSON（予報・警報・アメダス）を使う。利用は
公共データ利用規約（第1.0版）準拠で出典明記が条件。仕様保証は無いため、
JSON の形が変わったら欠測として記録され続ける（推測で埋めない）。
取得は平日1日4回の小さな GET のみ。

## 実行

```
docker compose -f docker-compose.weatherrecorder.yml up -d --build
docker compose -f docker-compose.weatherrecorder.yml logs -f
go run ./apps/weatherrecorder smoke   # 取得して表示のみ（追記しない）
```
