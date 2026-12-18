# jepxrecorder（H-0024 電力価格×仲値フロー）

JEPXスポット市場の翌日受渡価格を毎日 18:30 JST に1回取得し
（失敗時は 19:30 / 20:30 に再試行、最大3回/日）、受渡日キーで
追記専用 JSONL（`jepx_log.jsonl`）に記録する常駐記録器。
仮説カードは `research/lab/hypotheses/H-0024-jepx-nakane.yaml`（+ .md）。

- 主特徴量（定義 v1、カードで事前固定）: 受渡日の東京エリアプライス
  48コマ平均 `tokyo_mean_yen_kwh`、前受渡日平均に対する変化率
  `tokyo_change_pct`。翌日価格は前日に公表されるため
  known_time（保守的に取得時刻）< 当日 9:55 を満たす。
- 補助観測（システムプライス平均、東京エリアプライス最大値）も
  同じ行に残すが、評価に使う場合は新試行として数える（カード参照）。
- 取得失敗が全スロットで続いた日は `day_status: missed` 行を残す。
  過去日付・明後日以降の日付の行の追記は機械的に拒否する
  （バックフィル禁止）。
- 公示日キー（`date` = 受渡日）で H-0019 予測ログの実績 R と結合できる。
- 計測意味論段階2（2026-12-18設計）で `stored_at`（追記+fsync直前の
  時刻）と `published_at`（CSV応答の Last-Modified、サーバが送る場合のみ）を
  追加。切替前の行には無い。特徴量の定義は不変（`definition_version` は
  上げない）。
- 4月1日受渡分は前受渡日が前年度CSVにあるため
  `tokyo_change_pct` が欠測になる（年1日、理由を `missing` に残す）。

## データ源と規約

出典：日本卸電力取引所（JEPX）スポット市場公表データ
（https://www.jepx.jp/）。公式「免責事項・著作権」を 2026-12-13 に
確認済み。著作権は JEPX にあり利用時は出所明示が条件。
自動取得・二次利用・商用利用については許可も禁止も記載なし。
取得は1日1回の小さな GET のみ（年度CSV、約3MB）に抑える。
CSV の列位置は 2026-12-13 に実測確認（0=年月日、1=時刻コード、
5=システムプライス、8=エリアプライス東京）。形が変われば
欠測として記録され続ける（推測で埋めない）。

## 実行

```
docker compose -f docker-compose.jepxrecorder.yml up -d --build
docker compose -f docker-compose.jepxrecorder.yml logs -f
go run ./apps/jepxrecorder smoke   # 翌日分を取得して表示のみ（追記しない）
```
