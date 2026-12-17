package model

import "testing"

func TestReadOnlyPolicy_AllowRequest(t *testing.T) {
	policy := NewReadOnlyPolicy("https://iacademy-college.neolms.com")

	tests := []struct {
		name    string
		method  string
		url     string
		allowed bool
	}{
		// Safe read methods
		{
			name:    "GET dashboard allowed",
			method:  "GET",
			url:     "https://iacademy-college.neolms.com/user_dashboard",
			allowed: true,
		},
		{
			name:    "GET even with comment path allowed",
			method:  "GET",
			url:     "https://iacademy-college.neolms.com/student_lesson/comment/123",
			allowed: true,
		},
		{
			name:    "HEAD allowed",
			method:  "HEAD",
			url:     "https://iacademy-college.neolms.com/files/42/slides.pdf",
			allowed: true,
		},

		// Explicitly allowed widget read POSTs
		{
			name:    "POST user_to_do_widget allowed",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/user_to_do_widget/list",
			allowed: true,
		},
		{
			name:    "POST class_lists_widget completed allowed",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/class_lists_widget/completed",
			allowed: true,
		},

		// Blocked mutating endpoints (from v0 auth.js blocklist)
		{
			name:    "POST student_dropbox_assignment submit blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/student_dropbox_assignment/submit/999",
			allowed: false,
		},
		{
			name:    "POST dropbox submit blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/dropbox/123/submit",
			allowed: false,
		},
		{
			name:    "PUT assignment submit blocked",
			method:  "PUT",
			url:     "https://iacademy-college.neolms.com/student_freeform_assignment/456/submit",
			allowed: false,
		},
		{
			name:    "POST quiz submit blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/student_quiz_assignment/submit/789",
			allowed: false,
		},
		{
			name:    "POST quiz answer blocked (case-insensitive)",
			method:  "post",
			url:     "https://iacademy-college.neolms.com/Quiz/789/Answer",
			allowed: false,
		},
		{
			name:    "POST task create blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/task/create",
			allowed: false,
		},
		{
			name:    "POST task new blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/task/new",
			allowed: false,
		},
		{
			name:    "POST message send blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/messages/send",
			allowed: false,
		},
		{
			name:    "POST inbox send blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/inbox/send_reply",
			allowed: false,
		},
		{
			name:    "PATCH comment blocked",
			method:  "PATCH",
			url:     "https://iacademy-college.neolms.com/student_lesson/comment",
			allowed: false,
		},
		{
			name:    "POST upload blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/files/upload",
			allowed: false,
		},
		{
			name:    "POST attachment create blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/attachments/create",
			allowed: false,
		},
		{
			name:    "POST attachment upload blocked",
			method:  "POST",
			url:     "https://iacademy-college.neolms.com/attachment/upload",
			allowed: false,
		},
		{
			name:    "DELETE enroll blocked",
			method:  "DELETE",
			url:     "https://iacademy-college.neolms.com/class/123/enroll",
			allowed: false,
		},
		{
			name:    "empty method blocked",
			method:  "",
			url:     "https://iacademy-college.neolms.com/user_dashboard",
			allowed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := policy.AllowRequest(tc.method, tc.url)
			if got != tc.allowed {
				t.Fatalf("AllowRequest(%q, %q) = (%v, %q), want %v", tc.method, tc.url, got, reason, tc.allowed)
			}
			if !got && reason == "" {
				t.Fatalf("AllowRequest(%q, %q) returned empty reason for blocked request", tc.method, tc.url)
			}
		})
	}
}

func TestReadOnlyPolicy_IsAllowedDetailURL(t *testing.T) {
	policy := NewReadOnlyPolicy("https://iacademy-college.neolms.com")

	tests := []struct {
		name    string
		url     string
		allowed bool
	}{
		{
			name:    "dashboard allowed",
			url:     "https://iacademy-college.neolms.com/user_dashboard",
			allowed: true,
		},
		{
			name:    "student class show allowed",
			url:     "https://iacademy-college.neolms.com/student_class/show/12345",
			allowed: true,
		},
		{
			name:    "student lessons list allowed",
			url:     "https://iacademy-college.neolms.com/student_lessons/list/12345",
			allowed: true,
		},
		{
			name:    "student lesson section show allowed",
			url:     "https://iacademy-college.neolms.com/student_lesson/show/12345?lesson_id=1&section_id=2",
			allowed: true,
		},
		{
			name:    "student assignments list allowed",
			url:     "https://iacademy-college.neolms.com/student_assignments/list/12345",
			allowed: true,
		},
		{
			name:    "dropbox assignment detail allowed",
			url:     "https://iacademy-college.neolms.com/student_dropbox_assignment/show/99",
			allowed: true,
		},
		{
			name:    "freeform assignment detail allowed",
			url:     "https://iacademy-college.neolms.com/student_freeform_assignment/show/100",
			allowed: true,
		},
		{
			name:    "offline assignment detail allowed",
			url:     "https://iacademy-college.neolms.com/student_offline_assignment/show/101",
			allowed: true,
		},
		{
			name:    "quiz assignment detail allowed",
			url:     "https://iacademy-college.neolms.com/student_quiz_assignment/show/102",
			allowed: true,
		},
		{
			name:    "file download path allowed",
			url:     "https://iacademy-college.neolms.com/files/555/lecture.pdf?lmsauth=abc",
			allowed: true,
		},
		{
			name:    "relative detail path allowed",
			url:     "/student_lesson/show/12345?lesson_id=1",
			allowed: true,
		},
		{
			name:    "submit URL rejected",
			url:     "https://iacademy-college.neolms.com/student_dropbox_assignment/submit/99",
			allowed: false,
		},
		{
			name:    "file upload path rejected even under /files/",
			url:     "https://iacademy-college.neolms.com/files/upload",
			allowed: false,
		},
		{
			name:    "off-host URL rejected",
			url:     "https://evil.example.com/student_class/show/12345",
			allowed: false,
		},
		{
			name:    "javascript scheme rejected",
			url:     "javascript:alert(1)",
			allowed: false,
		},
		{
			name:    "unknown admin path rejected",
			url:     "https://iacademy-college.neolms.com/admin/settings",
			allowed: false,
		},
		{
			name:    "empty URL rejected",
			url:     "",
			allowed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := policy.IsAllowedDetailURL(tc.url); got != tc.allowed {
				t.Fatalf("IsAllowedDetailURL(%q) = %v, want %v", tc.url, got, tc.allowed)
			}
		})
	}
}
