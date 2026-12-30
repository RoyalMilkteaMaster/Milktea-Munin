# 發行與更新

公開原始碼與發行包分開檢查。以下命令都只在本機執行，不會提交、上傳或發布。

## 檢查公開原始碼

```bash
go run ./cmd/munin release-check-source .
go run ./cmd/munin release-check-source --marker "<不得公開的文字>" .
```

- 目錄本身有 `.git` 時，檢查已追蹤與未被排除的檔案，並檢查已暫存但與工作目錄不同的內容。沒有 `.git`（例如解壓的 ZIP）時，檢查目錄內每一個檔案。
- 檔案須位於 `release/source-paths.txt` 列出的位置。私人附錄、`docs/work/`、使用者資料、憑證、執行狀態與建置產物即使位於核准位置也會被擋下。
- 內容檢查涵蓋常見憑證格式、這台電腦的家目錄路徑與 `--marker` 指定的文字，後者也比對檔名。報告只列檔名與原因。程式無法判斷一般文字是否屬於個人資料，發布前仍須由本人查看差異。
- 不檢查過去的 Git 歷史。

## 發行前的測試

`cmd/munin` 的測試含大型的列舉、生成與變異測試，單獨執行約 17 分鐘，超過 `go test` 預設的 10 分鐘上限。整套執行時一律加上 `-timeout 30m`：

```bash
go vet ./... && go build ./... && go test -count=1 -timeout 30m ./...
```

需要較快得到結果時，照下列固定的分批執行。八批合起來就是全部測試，沒有任何一批縮小範圍。最多同時執行四批，不要同時執行兩份整套測試，否則會因互相爭用而逾時。每一批都須列出 `結束碼 0`：

```bash
go test -count=1 -timeout 30m $(go list ./... | grep -v '/cmd/munin$'); echo "其他套件：結束碼 $?"

out=$(mktemp -d); go test -c -o "$out/munin.test" ./cmd/munin; cd cmd/munin
big='TestLifecycleKeepsItsPromises|TestLifecycleKeepsItsPromisesForEveryPair|TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame'
"$out/munin.test" -test.list . | grep '^Test' | grep -vxE "$big" > "$out/list"
batch() { "$out/munin.test" -test.v -test.timeout 30m -test.run "$2" > "$out/$1.log" 2>&1; echo "$1：結束碼 $?"; }

for k in 0 1 2 3; do
  batch "一般-$k" "^($(awk "NR%4==$k" "$out/list" | paste -sd'|' -))\$" &
done; wait
batch 生成 '^TestLifecycleKeepsItsPromises$' &
batch 相鄰組合 '^TestLifecycleKeepsItsPromisesForEveryPair$' &
batch 變異 '^TestMutatedRecoveryRecordsAreRefusedOrMeanTheSame$' &
wait
```

`一般` 的四批由編譯後的測試清單平均分配，新增的測試會自動納入。生成測試預設 80 個種子，`MUNIN_LIFE_SEEDS=2000` 可增加。失敗的訊息會附上重播這一個種子的指令。

## 建立與檢查發行包

```bash
go run ./cmd/munin release-build --version v1.0.0 --platform linux/amd64,windows/amd64 \
  --source https://<發布位置>/releases/latest/download
go run ./cmd/munin release-check-package --marker "<不得公開的文字>" dist/v1.0.0/*.zip
```

產物位於 `dist/<版本>/`，包含每個平台一個 `munin_<版本>_<系統>_<架構>.zip` 與 `SHA256SUMS`，須一起上傳到同一個 GitHub Release。`--source` 會寫入執行檔，作為日後檢查更新的位置。

建置前會先執行公開原始碼檢查，可用 `--marker` 指定不得公開的文字，未通過就不建立發行包。執行檔只由檢查過的檔案建置，被 Git 排除的檔案不會編入。沒有 `.git` 的目錄會檢查所有檔案，請用 `--out` 把產物放在原始碼目錄以外。

`release-check-package` 會重建壓縮檔並逐位元組比對，擋下 ZIP 註解與夾帶資料。須使用與建置時相同的 Go 版本。

發行包只含指定平台的執行檔與 `release/package-files.txt` 逐檔列出的資源。新增 Skills 資源時在該檔加一行，位置限於 `skills/`、`ai-platforms/`、`README.md`、`LICENSE` 與 `NOTICE`。升級或新增 Go 模組時，把它附帶的授權檔與聲明原文更新到 `NOTICE`，升級 Go 時也核對 Go 的授權檔。

## 更新

安裝位置是整個發行包，執行檔與隨附資源須留在同一目錄。平台安裝命令會把它複製到 `.munin/app/`，不會用舊的下載檔取代已安裝的新版。更新只替換發行包的檔案，不會經由符號連結寫到安裝位置以外。備份只供原安裝位置使用，更新後搬移過目錄時，須先移回原位置才能回復。

| 命令 | 行為 |
|---|---|
| `munin update` | 立即檢查，不變更 |
| `munin update --confirm <版本>` | 使用者確認該版本後更新 |
| `munin update --rollback` | 回復更新前保留的上一版 |
| `munin update --auto` | 供平台接入、管理流程或 Keeper 觸發。依設定執行，24 小時內最多檢查一次（上次無法檢查時為 1 小時），無事時不輸出，可重複呼叫。已接入的 Claude Code 在新對話啟動時於背景觸發 |

結束碼：`0` 完成或無事，`1` 失敗，`2` 用法錯誤，`3` 有新版本待使用者決定。

設定在 `.munin/config.json` 的 `update` 鍵，省略的欄位採預設值。以 `munin settings` 調整，執行它查看設定時也會觸發 `--auto` 的檢查：

| 欄位 | 值 |
|---|---|
| `mode` | `confirm`（預設，自動檢查、確認後更新）、`manual`（不自動檢查）、`auto`（符合條件時自動更新，其餘仍待確認） |
| `auto_allow` | `patch`（預設，主、次版本相同）、`minor`（主版本相同） |
| `source` | 版本來源網址，預設為發行時寫入的位置。須為 HTTPS |

## 狀態與失敗

`.munin/update/state.json` 記錄 `checked_at`、`current`、`latest`、`result` 與 `skipped`，`current` 在安裝的執行檔無法使用時為空。程式以 `release.LoadState` 讀取。

| `result` | 安裝狀態 |
|---|---|
| `current`、`available` | 已是最新，或有新版本待決定 |
| `updated`、`rolled_back` | 已更新，或已依使用者要求回復 |
| `check_failed`、`download_failed` | 未變更，仍使用原版本 |
| `restored` | 套用失敗或中斷，已恢復原版本 |
| `restore_failed` | 未能放回上一版，實際版本見 `current`。備份仍在 `.munin/update/applying/`，回復時則在 `previous/`。依輸出的命令重試 |

新版須先通過校驗碼、內容位置與試執行，才會替換檔案。替換途中被中斷時，下一次執行 `munin update` 會先恢復。安裝位置的執行檔無法執行時，改用備份中的執行檔，例如 `.munin/update/applying/files/munin update`。套用失敗或使用者回復過的版本不再自動套用。
