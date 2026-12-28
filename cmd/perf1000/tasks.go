package main

import (
	"fmt"
	"net/http"
	"sync"
)

type dispatch struct {
	Phase   string   `json:"phase"`
	Request string   `json:"request_id"`
	ID      uint64   `json:"task_id"`
	Attempt int      `json:"attempt_id"`
	Agents  []uint64 `json:"agents"`
}

type receipt struct {
	Task     uint64 `json:"task_id"`
	Attempt  int    `json:"attempt_id"`
	Agent    uint64 `json:"agent_id"`
	Target   uint64 `json:"target_id"`
	Accepted bool   `json:"accepted"`
}

type taskLedger struct {
	Run      string     `json:"run"`
	Created  []dispatch `json:"created"` // 只有一个创建协程
	mu       sync.Mutex
	Receipts []receipt `json:"receipts"`
}

// 模拟节点没有执行器。仅应答本轮标记的只读任务，绝不下发重启。
func createTask(a *api, r *recorder, l *taskLedger, phase string, project uint64, targets []uint64) {
	client := *a
	marker := "perf1000"
	if l != nil {
		marker = l.Run
		client.requestID = fmt.Sprintf("%s-%06d", marker, len(l.Created)+1)
	}
	req := map[string]any{
		"action": "config_fetch", "agent_ids": targets,
		"payload": map[string]string{"simulation": marker, "request": client.requestID},
	}
	var data struct {
		Task struct {
			ID      uint64 `json:"id"`
			Attempt int    `json:"attempt_id"`
		} `json:"task"`
	}
	_ = r.measure("dispatch/create", func() error {
		if err := client.call(authJWT, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/ops-tasks", project), req, &data); err != nil {
			return err
		}
		if data.Task.ID == 0 || data.Task.Attempt == 0 {
			return fmt.Errorf("missing task identity")
		}
		return nil
	})
	if l != nil {
		l.Created = append(l.Created, dispatch{phase, client.requestID, data.Task.ID, data.Task.Attempt, targets})
	}
}

func pullTasks(a *api, r *recorder, l *taskLedger, agent uint64, prefix string) {
	var tasks struct {
		List []struct {
			Target  uint64 `json:"target_id"`
			ID      uint64 `json:"task_id"`
			Attempt int    `json:"attempt_id"`
			Action  string `json:"action"`
			Payload struct {
				Simulation string `json:"simulation"`
			} `json:"payload"`
		} `json:"list"`
	}
	if err := r.measure("dispatch/pull", func() error {
		return a.call(authAgent, http.MethodGet, prefix+"ops-tasks?limit=5", nil, &tasks)
	}); err != nil || l == nil {
		return
	}
	for _, t := range tasks.List {
		err := r.measure("dispatch/result", func() error {
			if t.Action != "config_fetch" || t.Payload.Simulation != l.Run || t.ID == 0 || t.Attempt < 1 || t.Target == 0 {
				return fmt.Errorf("refusing foreign task or incomplete identity")
			}
			return a.call(authAgent, http.MethodPost, fmt.Sprintf("%sops-tasks/%d/result", prefix, t.Target),
				map[string]string{"status": "success", "message": "simulated read only"}, nil)
		})
		l.mu.Lock()
		l.Receipts = append(l.Receipts, receipt{t.ID, t.Attempt, agent, t.Target, err == nil})
		l.mu.Unlock()
	}
}
