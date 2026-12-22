package main

import (
	"context"
	"strings"
	"testing"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/config"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/sink"
)

type stubNotionSyncStore struct{}

func (s *stubNotionSyncStore) UpsertNotionSyncMapping(context.Context, model.NotionSyncMapping) error {
	return nil
}

func (s *stubNotionSyncStore) GetNotionSyncMapping(context.Context, model.EntityType, string) (*model.NotionSyncMapping, error) {
	return nil, nil
}

func (s *stubNotionSyncStore) ListNotionSyncMappings(context.Context, model.EntityType) ([]model.NotionSyncMapping, error) {
	return nil, nil
}

func TestBuildSyncSinkNone(t *testing.T) {
	cfg := &config.Config{SinkType: "none"}
	got, err := buildSyncSink(cfg, nil, nil)
	if err != nil {
		t.Fatalf("buildSyncSink(none): %v", err)
	}
	if _, ok := got.(*sink.NoopSink); !ok {
		t.Fatalf("got %T, want *sink.NoopSink", got)
	}
	if got.Name() != "none" {
		t.Fatalf("Name() = %q, want none", got.Name())
	}
}

func TestBuildSyncSinkStudyHubRequiresDatabase(t *testing.T) {
	cfg := &config.Config{
		SinkType:                 "studyhub",
		NotionToken:              "secret_test",
		NotionAPIBaseURL:         "http://127.0.0.1:9999",
		NotionLearningTopicsDBID: "db-topics",
		NotionSchoolPlannerDBID:  "db-planner",
		NotionNotesDBID:          "db-notes",
		NotionCourseTemplateID:   "tmpl-course",
		NotionMaxFileBytes:       config.DefaultNotionMaxFileBytes,
	}
	if _, err := buildSyncSink(cfg, nil, nil); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("expected DATABASE_URL error when syncStore is nil, got %v", err)
	}
}

func TestBuildSyncSinkStudyHubValid(t *testing.T) {
	blobStore, err := repository.NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	cfg := &config.Config{
		SinkType:                 "studyhub",
		NotionToken:              "secret_test",
		NotionAPIBaseURL:         "http://127.0.0.1:9999",
		NotionLearningTopicsDBID: "db-topics",
		NotionSchoolPlannerDBID:  "db-planner",
		NotionNotesDBID:          "db-notes",
		NotionCourseTemplateID:   "tmpl-course",
		NotionActiveSemester:     "SM 2",
		NotionMaxFileBytes:       config.DefaultNotionMaxFileBytes,
	}
	got, err := buildSyncSink(cfg, &stubNotionSyncStore{}, blobStore)
	if err != nil {
		t.Fatalf("buildSyncSink(studyhub): %v", err)
	}
	if _, ok := got.(*sink.StudyHubNotionSink); !ok {
		t.Fatalf("got %T, want *sink.StudyHubNotionSink", got)
	}
	if got.Name() != "studyhub" {
		t.Fatalf("Name() = %q, want studyhub", got.Name())
	}
}

func TestBuildSyncSinkInvalidType(t *testing.T) {
	cfg := &config.Config{SinkType: "invalid"}
	if _, err := buildSyncSink(cfg, nil, nil); err == nil {
		t.Fatalf("expected error for invalid SINK_TYPE")
	}
}
