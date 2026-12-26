// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"log/slog"
	"strings"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
)

// ResolveProjectName returns the project's current name, or storedName (the copy
// saved on the committee) when it cannot be looked up. It may return "".
// Callers bound ctx; notifications are sent with or without a project name.
func ResolveProjectName(ctx context.Context, reader port.ProjectReader, projectUID, storedName string) string {
	if reader != nil && projectUID != "" {
		name, err := reader.Name(ctx, projectUID)
		if err != nil {
			slog.WarnContext(ctx, "project name lookup failed — using the name stored on the committee",
				"error", err, "project_uid", projectUID)
		} else if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return strings.TrimSpace(storedName)
}
