package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/notify"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

func TestNotifyReportResultStatuses(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		report   *notify.RouteReport
		want     string
		wantErr  bool
		wantReas string
	}{
		{name: "no routes", report: &notify.RouteReport{Scope: "global"}, want: hookinvocation.StatusSkipped, wantReas: "no_routes"},
		{name: "route query failed", report: &notify.RouteReport{RouteError: "db down"}, want: hookinvocation.StatusFailed, wantErr: true, wantReas: "route_query_failed"},
		{name: "all disabled", report: &notify.RouteReport{Deliveries: []notify.RouteDeliveryResult{{ChannelID: "c1", Status: "skipped"}}}, want: hookinvocation.StatusSkipped, wantReas: "all_channels_skipped"},
		{name: "partial", report: &notify.RouteReport{Deliveries: []notify.RouteDeliveryResult{{ChannelID: "c1", Status: "success"}, {ChannelID: "c2", Status: "failed", Error: "boom"}}}, want: hookinvocation.StatusPartialFailed, wantErr: true},
		{name: "all failed", report: &notify.RouteReport{Deliveries: []notify.RouteDeliveryResult{{ChannelID: "c1", Status: "failed", Error: "boom"}}}, want: hookinvocation.StatusFailed, wantErr: true},
		{name: "success", report: &notify.RouteReport{Deliveries: []notify.RouteDeliveryResult{{ChannelID: "c1", Status: "success", StartedAt: now, FinishedAt: now}}}, want: hookinvocation.StatusSuccess},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, response, errText := notifyReportResult(tc.report)
			if status != tc.want || (errText != "") != tc.wantErr {
				t.Fatalf("status=%s err=%q, want %s err=%v", status, errText, tc.want, tc.wantErr)
			}
			if tc.wantReas != "" && response["reason"] != tc.wantReas {
				t.Fatalf("reason=%v, want %s", response["reason"], tc.wantReas)
			}
		})
	}
}

func TestRecordNotifyDeliveriesWritesChildren(t *testing.T) {
	db := storetest.OpenDB(t)
	projectID := seedIdentityProject(t, db, "hook-notify", "Hook Notify")
	rec := hookinvocation.NewStore(db)
	ctx := context.Background()
	parent := rec.Begin(ctx, hookinvocation.Input{Type: hookinvocation.TypeRunNotify, ProjectID: projectID, RunID: "run-1"})
	if parent == nil {
		t.Fatal("parent Begin failed")
	}
	now := time.Now()
	recordNotifyDeliveries(ctx, rec, parent.ID(), projectID, notify.EventBuildFailed, &notify.RouteReport{
		Scope: "global",
		Deliveries: []notify.RouteDeliveryResult{
			{ChannelID: "ok", Status: "success", StartedAt: now, FinishedAt: now},
			{ChannelID: "bad", Status: "failed", Error: "send failed", StartedAt: now, FinishedAt: now},
			{ChannelID: "off", Status: "skipped", Reason: "channel_disabled", StartedAt: now, FinishedAt: now},
		},
	})
	children, err := rec.List(ctx, hookinvocation.ListFilter{ProjectID: projectID, ParentID: parent.ID()})
	if err != nil || len(children.Items) != 3 {
		t.Fatalf("children = %#v, %v", children, err)
	}
	statuses := map[string]int{}
	for _, child := range children.Items {
		statuses[child.Status]++
		if child.Type != hookinvocation.TypeNotificationDelivery {
			t.Fatalf("child type = %s", child.Type)
		}
	}
	if statuses["success"] != 1 || statuses["failed"] != 1 || statuses["skipped"] != 1 {
		t.Fatalf("unexpected delivery statuses: %#v", statuses)
	}
}
