# イメージ来歴ラベル（gitコミットの焼き込み）

## 目的

稼働中イメージがどのgitコミットからビルドされたかを、イメージ自体から
逆引きできるようにする。従来はGoバイナリに `vcs.revision` スタンプがなく
（Dockerビルドで `.git` がコンテキスト外）、イメージにもVCSラベルがなかった
ため、イメージIDとビルド元クローンのHEADの対応は作成時刻とデプロイ記録
からの推定だった。

## ラベル

対象はGoイメージ6系統（`apps/bot`、`apps/api`、`apps/tickrecorder`、
`apps/h0019predlog`、`apps/weatherrecorder`、`apps/jepxrecorder`）。
各Dockerfileが build-arg を受け取り、最終イメージに次のラベルを焼く。

| ラベル | 値 |
|---|---|
| `org.opencontainers.image.revision` | ビルド元コミット（`git rev-parse HEAD` のフルハッシュ） |
| `jp.aoyamacreate.moon-bot.git-dirty` | ビルド時に作業ツリーが汚れていたか（`true` / `false`） |

値の意味:

- `unknown`: ビルド呼び出し側が渡さなかった。記録なしであり、
  「クリーンだった」意味ではない。推測で埋めない。
- `git-dirty=true`: コミットだけではイメージ内容を再現できない。
  未コミット変更が含まれている可能性がある。
- ラベルはビルド呼び出し側の申告であり、暗号的な証明ではない。
  申告手順（下記）を守ることで推定から記録へ格上げする。

## ビルド手順

### Paper bot系統（docker-compose.yml）

`make dev` はMakefileが `GIT_COMMIT` / `GIT_DIRTY` を自動で求めて
exportし、composeがbuild-argへ転送する。手動でcomposeを叩く場合は
環境変数で渡す。

```bash
GIT_COMMIT=$(git rev-parse HEAD) \
GIT_DIRTY=$([ -n "$(git status --porcelain)" ] && echo true || echo false) \
  docker compose up -d --build api bot
```

### 記録器（standalone compose）

各composeファイル冒頭にも同じ手順を書いてある。

```bash
GIT_COMMIT=$(git rev-parse HEAD) \
GIT_DIRTY=$([ -n "$(git status --porcelain)" ] && echo true || echo false) \
  docker compose -f docker-compose.tickrecorder.yml up -d --build
```

`GIT_COMMIT` を `.env` に書かない。古い値が残り、実態とずれたラベルが
焼かれるため。値はビルドのたびにその場で求める。

## 確認

```bash
docker image inspect -f '{{ index .Config.Labels "org.opencontainers.image.revision" }}' <image>
docker image inspect -f '{{ index .Config.Labels "jp.aoyamacreate.moon-bot.git-dirty" }}' <image>
```

稼働中コンテナからは `docker inspect -f '{{.Image}}' <container>` で
イメージIDを取り、同じ形で引く。

## 既存イメージについて

この変更より前にビルドされたイメージにはラベルがない（`unknown` ではなく
ラベル自体が不在）。過去分を遡って付けることはしない。次回ビルドから
記録が始まる。
