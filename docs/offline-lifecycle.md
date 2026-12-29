# 兩台設備離線更正、封存與遺忘實測

驗證同一位使用者的兩台設備共用一個私人 Git 庫時，離線修改、儲存與同步中斷、更正、封存、遺忘及重匯的結果（A07、A09、A14）。全部為合成資料。單項規則見 [memory-lifecycle.md](memory-lifecycle.md)、[git-sync.md](git-sync.md) 與 [memory-import.md](memory-import.md)。

2026-12-29，WSL，Go 1.27.5。

## 執行

```bash
go test -count=1 ./tests/offline-lifecycle
```

需要 Linux 或 macOS、Go 與 Git，約 30 秒。原生 Windows 不編譯這個套件。以 root 執行時略過儲存中斷的測試。

- 每台設備是一組獨立的暫存目錄：家目錄、本機狀態目錄、記憶庫與專案的位置都不同，執行編譯後的 `munin`。
- 遠端是暫存目錄下的本機 bare repo。離線以移走它模擬。
- 兩台各有自己下載的同一份 Claude 匯出檔，位置不同，對話識別相同。
- 30 天的期限以指定的時間呼叫 `memory.RemoveExpired` 與 `memory.Recoverables` 核對，不更改系統時間。每日摘要以指定的日期寫入，包含跨年的兩天。

## 結果

| 情境 | 觀察結果 | 測試 |
|---|---|---|
| 辨認專案 | 兩台路徑不同，遠端網址分別為 https 與 ssh 寫法，得到相同的專案識別 | `TestOfflineEditsMeetWithoutLeaks` |
| 離線修改 | 獨立條目在兩台都生效。同一偏好以先到遠端的一方為現值，另一方待確認。使用者在一台決定後，另一台取得相同結果 | 同上 |
| 路徑與憑證 | 命令拒絕保存憑證。手寫在記憶庫的憑證與路徑留在原設備並說明原因。追蹤清單、遠端全部歷史與另一台的副本都沒有路徑、憑證與 `private/` 內容 | 同上 |
| 記憶檔案不能寫入 | 更正與遺忘都回報失敗，記憶庫不變，沒有留下復原紀錄 | `TestInterruptedStorageIsReportedAndResumed` |
| 只有 Git 不能寫入 | 回報檔案已保存、本機 Git 未完成、遠端尚未同步。另一台維持原有內容，恢復後續做 | 同上 |
| 遠端連不上或拒絕 | 本機已提交，遠端回報尚未同步，恢復後送達另一台 | `TestInterruptedRemoteIsReportedAndResumed` |
| 推送途中強制結束 | 遠端沒有收到內容，重新執行即送達，不需清理 | 同上 |
| 更正 | 兩台都只提供新值，深入查找也沒有舊值 | `TestLifecycleSurvivesSyncAndReimport` |
| 封存 | 兩台的日常讀取都不供應，深入查找都查得到 | 同上 |
| 遺忘，另一台先前已同步並匯入過，對話沒有新內容 | 兩台重複同步與重匯，正文與歷史索引都不再出現。同一份匯出檔的其他對話與之後新增的對話照常匯入 | 同上 |
| 30 天內復原 | 復原後條目版本與遺忘前相同，索引一併放回，另一台由同步取得 | 同上 |
| 期滿 | 期限前一分鐘仍可復原。期滿後移除 `forgotten.json` 與 `forgotten.key`，之後同步與重匯也不再出現 | 同上 |
| 一台遺忘，另一台離線修改 | 修改的一筆成為待確認，兩台的日常讀取都不供應，由使用者採用或捨棄。改適用範圍也算修改 | `TestForgetMeetsAnOfflineCorrection`、`TestForgetMeetsAnOfflineArchive` |
| 一台遺忘，另一台離線封存或搬檔，內容沒變 | 以遺忘為準，兩台的封存都不留原文，執行遺忘的電腦仍可復原。與誰先同步無關 | `TestForgetMeetsAnOfflineArchive` |
| 封存、遺忘、復原、徹底刪除與匯入成功 | 接著同步，另一台取得後即採用。離線或 Git 不能寫入時分別回報，不說成已同步。只列出、預覽與失敗時不同步 | `TestLifecycleCommandsSyncAfterSuccess` |
| 同一天各自更新進度 | 進度並列在同一筆摘要，合併後不再帶 `progress_sum`。遺忘概覽時這一筆保留，輸出列出識別與版本，照做後兩台都清除 | `TestForgettingAnOverviewListsTheMergedDaily` |

## 遺忘的對話與另一台的重匯

遺忘已同步的對話內容時，記憶庫留下只有雜湊的[排除記號](memory-lifecycle.md#排除記號)，一個對話一個。另一台的匯入、Keeper 使用的索引重建與讀取都採用。測試以 `memory.Import(Kind: ImportChats)` 核對 Keeper 走的路徑，沒有啟動 Keeper。

| 情形 | 結果 | 測試 |
|---|---|---|
| 另一台在遺忘後第一次匯入，或遺忘後才接入 | 不列出，不建索引，不提供原文 | `TestForgottenChatStaysGoneOnTheOtherDevice` |
| 另一台在遺忘前離線建了自己的索引，或遺忘後對話有新訊息 | 索引停止提供，檔案不變。新訊息也不匯入 | 同上 |
| 另一台改過索引 | 修改保留。改過正文的仍查得到，只改範圍的停止提供 | `TestEditedIndexSurvivesTheMark` |
| 一台遺忘後復原 | 記號移除，兩台恢復索引並可再匯入 | `TestForgetAndRestoreOnBothDevices` |
| 兩台遺忘同一筆，其中一台復原 | 條目回到兩台，**兩台都仍不匯入，也不提供索引**，直到另一台也復原 | 同上 |
| 兩台遺忘同一筆，其中一台先改過適用範圍 | 同上。改過的一台先遺忘對方復原的版本，再復原，就能恢復 | 同上 |
| 兩台各遺忘同一對話的不同條目，或各自匯入、各自遺忘 | 任一台都可先復原自己的一筆，不互相等待。全部復原後恢復匯入與索引 | 同上 |
| 同一台遺忘同一對話的兩筆，只復原一筆 | 兩台仍不匯入，直到兩筆都復原 | `TestTheLastRestoreReleasesTheMark` |
| 一台遺忘又復原，另一台離線遺忘同一筆，兩次遺忘在同一秒提交 | 以遺忘為準，兩台都不供應也不匯入，直到另一台復原 | 同上 |
| 徹底刪除或期滿 | 永久排除。另一台復原使同一筆回來後，再遺忘、再復原也不解除，三台結果相同。同一對話另有較早遺忘的一筆時，復原它也不解除 | `TestPermanentExclusionOutlivesLaterRestores`、`TestPurgeEndsEveryClaimOnTheChat` |
| 三台都遺忘，依序復原 | 直到最後一台復原，三台才恢復匯入 | `TestThreeDevicesAgree` |
| 還沒同步就復原，或復原後又遺忘 | 復原後這台立刻可再匯入，已取得其他設備的提交時也一樣。又遺忘則照樣排除 | `TestRestoreBeforeTheNextSync`、`TestFetchedCommitsDoNotUndoARestore` |
| 一台復原並同步後，另一台才遺忘 | 以另一台的遺忘為準，先復原的一台不再移除記號 | `TestTheMarkIsReleasedOnlyOnce` |
| 遺忘在移出內容以前中斷，重做後復原 | 記號照常移除 | `TestRedoneForgetStillReleasesTheMark` |
| 以 `--clean-history` 整理未送出的歷史，之後復原 | 記號照常移除 | `TestCleanedHistoryStillReleasesTheMark` |
| 一次復原多筆 | 移除的記號不算大量刪除，不另外詢問 | `TestRestoringManyIsNotAMassDeletion` |
| 匯入、保存或調整範圍等待寫入時，同步取得記號 | 以記號為準，不保存也不建索引 | `memory` 套件的 `TestMarksSyncedWhileWaitingAreRespected` |
| 兩台都只同步正式記憶（`memory-only`） | 記號仍同步，歷史索引不進 Git。另一台已有自己的索引時也收得到 | `TestExclusionFollowsMemoryOnly` |
| 兩台的資料夾中，`archive`、`archive/excluded` 或記號本身是連結（庫內、庫外、失效）、目錄或使用者的檔案，共 12 種 | 遺忘與復原的結果都不受影響，使用者的檔案與連結不變 | `TestWorkingTreeDoesNotAffectMarks`、`TestReceiverIgnoresLinksAtTheMark`、`TestRestoreKeepsAUserFile` |
| 復原期間資料夾換成連結，之後放回 | 記號正常移除，兩台恢復提供 | `TestRestoreWhileTheFolderIsMovedAway` |
| 使用者自己提交的檔案或連結占用記號的位置，共 6 種 | 移除不提交也不推送，並說明原因，檔案不變。移走後一起送出 | `TestRemovalWaitsWhenGitHoldsAUserFile` |
| 接收的一台因上述占用而不能合併 | 說明原因。已取得的記號仍有效，不匯入 | `TestFetchedMarksCountBeforeTheyAreMerged` |
| 使用者以 `git commit -a` 或 `git add -A` 自行提交 | `git status` 沒有多餘的修改，記號不會被刪除 | `TestMarksSurviveManualCommits` |
| 接收的一台不能執行 Git | 匯入與原文停止並說明，日常讀取照常 | `TestUnreadableGitStopsImport` |
| 遺忘後、同步前中斷 | Keeper 的核對仍判定需要同步，記號與移除一起送出 | `TestInterruptedForgetIsSyncedByKeeper` |
| 匯入紀錄讀不出來（格式錯誤、null、空檔、失效的連結、目錄） | 無關的內容照常同步，並說明沒有核對記號。移除對話條目的同步、匯入與復原都停止 | `TestDamagedImportRecordStopsOnlyWhatNeedsIt` |
| 遺忘的內容是本機限定、所屬專案曾隔離而沒有同步，或所在檔案不能同步 | 識別不進 Git，執行遺忘的電腦不再匯入，**另一台照常列為待分類** | `TestForgettingLeavesNothingNewInGit` |
| 已同步的條目先移到 `private/`，再遺忘或徹底刪除 | 不留記號，另一台照常匯入。有內容因此從 Git 移除時說明 | `TestForgettingWhatWasMovedToPrivateLeavesNoMark` |
| 索引有一行不能同步的備註（例如含本機路徑） | 已同步的條目照樣留下記號，備註不進 Git | `TestUnsyncableTextInTheIndexDoesNotCancelTheMark` |
| 由另一個執行環境負責 Git | 遺忘與復原都說明記號的狀態。改由這個環境負責後補上或移除 | `TestForgetSaysWhenAnotherEnvironmentRunsGit` |
| 遺忘時另一個程序持有同步鎖 | 只讀取，不改寫同步的紀錄 | `TestForgettingDoesNotWriteSyncRecords` |
| 遺忘時無法判定同步的範圍 | 照常遺忘，說明沒有留下記號 | `TestForgetSaysWhenItCannotLeaveAMark` |
| 條目有自訂欄位 `"excluded":true`，或記號的內容不完整、不在該位置 | 不是記號。條目照常查找、遺忘與同步 | `TestOnlyTheExactMarkExcludes` |
| 只有平台受隔離，或只有對話所屬的專案受隔離 | 讀不到原文的對話，有沒有記號時讀取、查找、匯入、原文與復原清單的輸出完全相同 | `TestMarksSayNothingAboutOtherProjects` |
| 改接到另一個記憶庫 | 先前的記號不帶過去，等待移除的也不影響新記憶庫中其他設備留下的記號 | `TestMarksStayInTheirOwnLibrary`、`TestPendingReleaseStaysInItsOwnLibrary` |
| 使用者以 `--exclude` 排除 | 只在那台有效，不留記號 | `TestOwnExclusionStaysOnThisDevice` |
| 來源是指定文件或原生記憶 | 識別含檔案位置，**另一台視為另一個項目，仍列為待分類**，沒有人決定就不保存 | `TestForgottenNoteIsOnlyOfferedOnTheOtherDevice`（指定文件） |

## 跨設備時要知道的事

- **復原內容只在執行遺忘的那台電腦。** 另一台的 `munin memory-restore` 列出 0 筆，也不能復原。那台電腦遺失或移除本機狀態目錄後，只能由 Git 歷史自行找回。
- **另一台要同步過才會停止使用。** 執行遺忘的電腦離線、設為手動同步或 `sync_storage=local`，或另一台還沒有取得時，另一台仍提供原本的內容。
- 遺忘不改寫 Git 歷史，舊提交仍含原本的內容。
- 另一台離線修改時只改了標題，待確認內容就仍含遺忘的正文，查找時也會列出。確定不要時，請捨棄。
- 另一台的 `import-record.json` 可能仍留有它自己匯入時的對話主題。這份紀錄只在那台電腦，有排除記號時查找不會顯示。
- 條目還沒提交到 Git 就遺忘，或在較早的版本已遺忘時，沒有記號，另一台仍會列為待分類。
- 期滿或徹底刪除後記號仍在，而且不能解除，見[排除記號](memory-lifecycle.md#排除記號)。
- 一台復原到另一台下次同步之間，記號暫時不在，見[排除記號](memory-lifecycle.md#排除記號)。

## 尚未驗證

- 真實的兩台電腦、網路遠端與登入方式、Windows 與 macOS 原生環境，以及 Windows 與 WSL 共用一份記憶庫。
- 真實的對話與匯出檔。來源格式依公開說明合成。
- 真正的斷電與磁碟已滿。儲存中斷以移除寫入權限模擬，推送中斷以強制結束整組程序模擬。
- 兩台設備的時鐘不一致。
- 原生記憶的跨設備重匯，以及由真實 Keeper 或排程觸發的索引重建。
