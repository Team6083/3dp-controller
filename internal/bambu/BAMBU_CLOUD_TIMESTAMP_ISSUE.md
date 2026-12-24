# Bambu Cloud API 時間欄位問題筆記

給 `internal/bambu` 實作參考：兩個雲端端點回傳的時間欄位語意不同，目前程式碼（`bambu_monitor.go` 用
`detail.CreateTime`/`detail.UpdateTime` 修正 `printStartTime`/`EndTime`）有踩到其中的時區陷阱。

## 涉及的端點

- `GET {apiBase}/v1/user-service/my/tasks` → `TaskListEntry`（`cloud_api.go`）：`startTime`/`endTime`/`costTime`
- `GET {apiBase}/v1/iot-service/api/user/task/{taskId}` → `TaskDetail`（`cloud_api.go`）：`create_time`/`update_time`

## 實際樣本（同一筆任務）

```json
// my/tasks
"startTime": "2026-07-10T09:59:06Z",
"endTime":   "2026-07-10T10:00:21Z",
"costTime":  23116

// task/{taskId}
"create_time": "2026-07-10 17:59:06",
"update_time": "2026-07-10 23:30:20"
// 同一筆資料的 plate 內容裡: "prediction": 23116
```

## 發現 1：`create_time`／`update_time` 是「沒有時區標記的本地時間（UTC+8）」，不是 UTC

`17:59:06 − 8h = 09:59:06`，跟 `startTime`（UTC，帶 `Z`）**完全對上，連秒數都一致**——兩者是同一個瞬間，只是
`create_time` 少了時區資訊。

`cloud_api.go` 目前的註解寫「`create_time`/`update_time` 沒有時區，當作 UTC 解析，可能跟帳號實際時區有偏差」，
且 `TaskDetailTimeLayout = "2006-01-02 15:04:05"` 沒有帶 offset，`time.Parse` 出來的 `time.Time` 會被當成 UTC——
但實際上這個字串是 **UTC+8 的當地時間**，等於解析結果會系統性地偏差 **+8 小時**。

`bambu_monitor.go` 目前用這兩個欄位去修正 `printStartTime`（用 `CreateTime`）跟設定 `job.EndTime`（用
`UpdateTime`），只要帳號不是 UTC+8 時區，這兩個修正值都會是錯的（且方向不一定是 +8，要看帳號實際時區，這個
offset 目前並非 API 回應裡的任何欄位，是帳號設定裡的時區）。

**建議**：優先用 `TaskListEntry.StartTime`/`EndTime`（RFC3339、有 `Z`，時區明確）做校正來源；`TaskDetail.CreateTime`
只在拿不到 `TaskListEntry` 時當備援，且要清楚標註「可能有時區偏差、不保證等於 UTC」。

## 發現 2：`update_time` 不等於「印表機實際結束列印的時間」

本例 `update_time` 換算成 UTC 是 `15:30:20`，比 `startTime`→`endTime` 實際結束的 `10:00:21Z` 晚了約 5.5 小時。
`update_time` 反映的是「這筆雲端任務紀錄最後一次被寫入的時間」（例如縮圖重新產生、狀態欄位被更新等後續處理），
不是印表機回報結束列印的那一刻。

`bambu_monitor.go` 目前用 `detail.UpdateTime` 設定 `job.EndTime`——這個值不只可能有時區偏差（見發現 1），語意上
也不等於實際結束時間，兩個問題會疊加。

**建議**：`EndTime` 應該優先用 `TaskListEntry.EndTime`；`UpdateTime` 不適合當作結束時間的代表值。

## 發現 3：`costTime` 不是實際印製耗時，是切片時的「預估」值

本例 `costTime = 23116`，跟同一筆資料 plate 裡的 `prediction`（`TaskDetailPlate.Prediction`，切片軟體的預估印製秒
數）**完全相同**；但 `startTime` 到 `endTime` 實際只經過 75 秒。這代表 `costTime` 是切片時寫死的靜態預估值，不會
隨印表機實際提早結束/失敗而更新——它跟 `TaskDetail.Context.Plates[0].Prediction` 是同一種東西，不是「量測到的耗
時」。

`cloud_api.go` 裡 `TaskListEntry.CostTime` 的註解已經寫「not consumed yet — unclear whether it's live-updating mid-
print or only finalized on completion」——現在可以確認答案：**它兩者都不是，是預估值，永遠不該被當成實際耗時使
用**。真正的實際耗時應該自己算 `EndTime - StartTime`（`TaskListEntry` 兩個 RFC3339 欄位相減），不要用 `CostTime`。

## 對照：本例這筆任務本身很可能是失敗/取消，不是正常完成

`startTime`→`endTime` 只有 75 秒，跟 6.25 小時的 `costTime`/`prediction` 差距懸殊，`status` 欄位在兩個端點分別回
傳 `4`（`TaskListEntry.Status`, int）與 `"4"`（`TaskDetail.Status`, string）——如果之後要用 `costTime` 或
`prediction` 做「這個任務有沒有正常印完」的判斷依據，這筆樣本說明光看那兩個欄位無法判斷是否成功；status 碼本身
的意義需要另外對照（目前程式碼庫沒有看到 status code 對照表）。

## 處理狀態

1. **時區標註** — 已處理。`TaskDetailTimeLayout` 的註解（`cloud_api.go`）已經改成講清楚這是已確認的系統性
   offset 錯誤，不是「可能」；`printStartTime` 校正邏輯裡用 `CreateTime` 的那條路徑維持「只在 `TaskListEntry`
   還沒對到資料時當 fallback」，並在註解裡標明是近似值。
2. **`printStartTime` 優先順序** — 確認本來就已經實作（`bambu_monitor.go`：`evaluate()` 裡先試
   `currentTaskListEntry(cached).StartTime`，對不到才 fallback 到 `matchingTaskDetail(cached).CreateTime`），這次
   沒有再改動，只是把原本寫死的 inline task-id 比對抽成 `currentTaskListEntry()` helper，跟 `matchingTaskDetail`
   的寫法一致。
3. **`job.EndTime` 來源** — 已處理。`buildJob()`（`bambu_monitor.go`）改成用
   `currentTaskListEntry(cached).EndTime`（RFC3339）解析，不再用 `TaskDetail.UpdateTime`；對不到資料或這個 task
   還在跑（`EndTime` 是空字串）時維持 `nil`。`TaskDetail.UpdateTime` 欄位保留在 struct 裡（`cloud_api.go`），只是
   加了註解說明「故意不用、只是保留來完整記錄 API 形狀」。
4. **`CostTime` 註解** — 已處理。`TaskListEntry.CostTime` 的註解改成寫明確認過的結論：這是切片軟體的靜態預估
   值，跟 `TaskDetailPlate.Prediction` 一樣，不是量測出來的耗時，不該在任何情境下當成 duration 使用。
5. **真實耗時 = `EndTime - StartTime`** — 沒有做成功能。目前 codebase 沒有地方需要顯示「一個已經結束的 job
   真正列印了多久」——`printer.Job` 的 `PrintDuration`/`TotalDuration` 是給**還在進行中**的 job 用的（`Progress`
   非 nil 時才有值），job 結束後這兩個欄位就變回 `nil`。這裡先留著當「以後如果需要，這樣算」的說明，不當成待辦
   事項——沒有實際需求前不要多加欄位。
