package synthesizer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	qoderauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/qoder"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/geminicli"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// FileSynthesizer generates Auth entries from OAuth JSON files.
// It handles file-based authentication.
type FileSynthesizer struct{}

// NewFileSynthesizer creates a new FileSynthesizer instance.
func NewFileSynthesizer() *FileSynthesizer {
	return &FileSynthesizer{}
}

// Synthesize generates Auth entries from auth files in the auth directory.
func (s *FileSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	out := make([]*coreauth.Auth, 0, 16)
	if ctx == nil || ctx.AuthDir == "" {
		return out, nil
	}

	entries, err := os.ReadDir(ctx.AuthDir)
	if err != nil {
		// A missing directory holds no auths; any other read failure keeps the loaded ones.
		if !errors.Is(err, fs.ErrNotExist) {
			ctx.RecordIncompleteFile(ctx.AuthDir)
		}
		return out, nil
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".json") {
			continue
		}
		full := filepath.Join(ctx.AuthDir, name)
		data, errRead := os.ReadFile(full)
		if errRead != nil {
			if !errors.Is(errRead, fs.ErrNotExist) {
				ctx.RecordIncompleteFile(full)
			}
			continue
		}
		if !json.Valid(data) {
			ctx.RecordIncompleteFile(full)
			continue
		}
		auths, _, errSynthesize := synthesizeFileAuths(ctx, full, data)
		if errSynthesize != nil {
			log.WithError(errSynthesize).Warnf("skipping auth file %s", name)
			continue
		}
		if len(auths) == 0 {
			continue
		}
		out = append(out, auths...)
	}
	return out, nil
}

// SynthesizeAuthFile generates Auth entries for one auth JSON file payload.
// It shares exactly the same mapping behavior as FileSynthesizer.Synthesize.
func SynthesizeAuthFile(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, error) {
	auths, _, errSynthesize := synthesizeFileAuths(ctx, fullPath, data)
	return auths, errSynthesize
}

// SynthesizeAuthFileDetailed generates Auth entries for one auth JSON file payload
// and reports whether a plugin auth parser claimed the file.
func SynthesizeAuthFileDetailed(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, bool, error) {
	return synthesizeFileAuths(ctx, fullPath, data)
}

func synthesizeFileAuths(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, bool, error) {
	if ctx == nil || len(data) == 0 {
		return nil, false, nil
	}
	now := ctx.Now
	metadata, perAccountExcluded, errMetadata := sdkauth.DecodeOAuthFileMetadata(data, false)
	if metadata == nil {
		if ctx.StrictFileParsing {
			return nil, false, fmt.Errorf("parse auth file: %w", errMetadata)
		}
		return nil, false, nil
	}
	if errMetadata != nil {
		if !errors.Is(errMetadata, sdkauth.ErrInvalidOAuthExclusions) {
			return nil, false, fmt.Errorf("auth file %s: %w", filepath.Base(fullPath), errMetadata)
		}
		log.WithError(errMetadata).Warnf("ignoring invalid excluded models in auth file %s", filepath.Base(fullPath))
	}
	if t, _ := metadata["type"].(string); strings.EqualFold(strings.TrimSpace(t), "gemini") {
		return nil, false, nil
	}
	provider, pluginRequired := sdkauth.OAuthFileProvider(metadata)
	defaultID := fileRelativeAuthID(ctx.AuthDir, fullPath)
	defaultFileName := filepath.Base(fullPath)
	if ctx.PluginAuthParser != nil {
		auths, handled, errParse := parsePluginFileAuths(ctx.PluginAuthParser, pluginapi.AuthParseRequest{
			Provider: provider,
			Path:     fullPath,
			FileName: defaultFileName,
			RawJSON:  data,
		}, ctx.AuthDir)
		if errParse != nil && ctx.StrictFileParsing {
			return nil, false, fmt.Errorf("parse plugin auth file: %w", errParse)
		}
		if errParse == nil && handled {
			if ctx.StrictFileParsing {
				for _, auth := range auths {
					if auth == nil {
						continue
					}
					if errWeight := coreauth.ValidateAuthWeight(auth); errWeight != nil {
						return nil, true, fmt.Errorf("invalid plugin auth weight in %s: %w", defaultFileName, errWeight)
					}
				}
			}
			auths = compactPluginAuths(auths)
			if len(auths) == 0 {
				return nil, true, nil
			}
			filePortalHint := ""
			for _, key := range []string{"oauth_provider", "portal"} {
				if raw, ok := metadata[key].(string); ok {
					if hint := strings.ToLower(strings.TrimSpace(raw)); hint != "" {
						filePortalHint = hint
						break
					}
				}
			}
			for index, auth := range auths {
				if auth == nil {
					continue
				}
				auth.FileName = strings.TrimSpace(auth.FileName)
				if auth.FileName == "" {
					auth.FileName = defaultFileName
				}
				auth.ID = strings.TrimSpace(auth.ID)
				if auth.ID == "" {
					auth.ID = defaultID
				}
				coreauth.NormalizeCredentialMetadata(auth.Metadata)
				if filePortalHint != "" {
					hasPortalHint := false
					for _, key := range []string{"oauth_provider", "portal"} {
						raw, _ := auth.Metadata[key].(string)
						if strings.TrimSpace(auth.Attributes[key]) != "" || strings.TrimSpace(raw) != "" {
							hasPortalHint = true
							break
						}
					}
					if !hasPortalHint {
						if auth.Metadata == nil {
							auth.Metadata = make(map[string]any)
						}
						if auth.Attributes == nil {
							auth.Attributes = make(map[string]string)
						}
						auth.Metadata["oauth_provider"] = filePortalHint
						auth.Attributes["oauth_provider"] = filePortalHint
						if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
							setter.SetMetadata(auth.Metadata)
						}
					}
				}
				if len(auths) > 1 {
					coreauth.MarkPluginVirtualAuth(auth, fullPath, index)
				}
				auth.CreatedAt = now
				auth.UpdatedAt = now
				if auth.Attributes == nil {
					auth.Attributes = make(map[string]string)
				}
				auth.Attributes[coreauth.AttributePath] = fullPath
				auth.Attributes[coreauth.AttributeSource] = fullPath
				auth.Attributes[coreauth.AttributeSourceBackend] = coreauth.AuthSourceFile
				if errWeight := sdkauth.ApplyOAuthFileMetadata(auth, metadata, true); errWeight != nil {
					return nil, true, fmt.Errorf("invalid plugin auth weight in %s: %w", defaultFileName, errWeight)
				}
				if rawNote, ok := metadata["note"].(string); ok {
					if trimmed := strings.TrimSpace(rawNote); trimmed != "" {
						auth.Attributes["note"] = trimmed
					}
				}
				if _, inherited := auth.Attributes[coreauth.AttributeFilePriority]; inherited {
					if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
						setter.SetMetadata(auth.Metadata)
					}
				}
				coreauth.InheritFileAuthKind(auth, metadata)
				ApplyAuthExcludedModelsMeta(auth, perAccountExcluded, resolveSynthesizedFileAuthKind(auth))
				auth.BindFileSnapshot(fullPath, data)
			}
			if len(auths) == 1 && strings.EqualFold(auths[0].Provider, "gemini-cli") {
				if virtuals := SynthesizeGeminiVirtualAuths(auths[0], metadata, now); len(virtuals) > 0 {
					for _, virtual := range virtuals {
						ApplyAuthExcludedModelsMeta(virtual, perAccountExcluded, "oauth")
					}
					return append(auths, virtuals...), true, nil
				}
			}
			return auths, true, nil
		}
	}
	if provider == "" || pluginRequired {
		return nil, false, nil
	}
	provider, label := sdkauth.OAuthFileIdentity(provider, metadata)
	// Use relative path under authDir as ID to stay consistent with the file-based token store.
	id := defaultID

	a := &coreauth.Auth{
		ID:       id,
		FileName: filepath.Base(fullPath),
		Provider: provider,
		Label:    label,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeSource:        fullPath,
			coreauth.AttributePath:          fullPath,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata:  metadata,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if errWeight := sdkauth.ApplyOAuthFileMetadata(a, metadata, false); errWeight != nil {
		return nil, false, fmt.Errorf("invalid auth weight in %s: %w", filepath.Base(fullPath), errWeight)
	}
	if provider == "qoder" {
		var storage qoderauth.QoderTokenStorage
		if errStorage := json.Unmarshal(data, &storage); errStorage == nil {
			if storage.Type == "" {
				storage.Type = "qoder"
			}
			a.Storage = &storage
		}
	}
	ApplyAuthExcludedModelsMeta(a, perAccountExcluded, resolveSynthesizedFileAuthKind(a))
	if provider == "gemini-cli" {
		if virtuals := SynthesizeGeminiVirtualAuths(a, metadata, now); len(virtuals) > 0 {
			for _, virtual := range virtuals {
				ApplyAuthExcludedModelsMeta(virtual, perAccountExcluded, resolveSynthesizedFileAuthKind(virtual))
			}
			a.BindFileSnapshot(fullPath, data)
			out := make([]*coreauth.Auth, 0, 1+len(virtuals))
			out = append(out, a)
			out = append(out, virtuals...)
			return out, false, nil
		}
	}
	a.BindFileSnapshot(fullPath, data)
	return []*coreauth.Auth{a}, false, nil
}

// SynthesizeGeminiVirtualAuths creates virtual auth entries for multi-project Gemini credentials.
func SynthesizeGeminiVirtualAuths(primary *coreauth.Auth, metadata map[string]any, now time.Time) []*coreauth.Auth {
	if primary == nil || metadata == nil {
		return nil
	}
	projects := splitGeminiProjectIDs(metadata)
	if len(projects) <= 1 {
		return nil
	}
	email, _ := metadata["email"].(string)
	shared := geminicli.NewSharedCredential(primary.ID, email, metadata, projects)
	primary.Disabled = true
	primary.Status = coreauth.StatusDisabled
	primary.Runtime = shared
	if primary.Attributes == nil {
		primary.Attributes = make(map[string]string)
	}
	primary.Attributes["gemini_virtual_primary"] = "true"
	primary.Attributes["virtual_children"] = strings.Join(projects, ",")
	provider := primary.Provider
	if provider == "" {
		provider = "gemini-cli"
	}
	label := primary.Label
	if label == "" {
		label = provider
	}
	virtuals := make([]*coreauth.Auth, 0, len(projects))
	for _, projectID := range projects {
		attrs := map[string]string{
			"runtime_only":           "true",
			"gemini_virtual_parent":  primary.ID,
			"gemini_virtual_project": projectID,
		}
		for _, key := range []string{"source", "path", "priority", "note"} {
			if value := strings.TrimSpace(primary.Attributes[key]); value != "" {
				attrs[key] = value
			}
		}
		for key, value := range primary.Attributes {
			if strings.HasPrefix(key, "header:") && strings.TrimSpace(value) != "" {
				attrs[key] = value
			}
		}
		metadataCopy := map[string]any{
			"email":             email,
			"project_id":        projectID,
			"virtual":           true,
			"virtual_parent_id": primary.ID,
			"type":              metadata["type"],
		}
		for _, key := range []string{"disable_cooling", "disable-cooling", "request_retry", "request-retry"} {
			if value, ok := metadata[key]; ok {
				metadataCopy[strings.ReplaceAll(key, "-", "_")] = value
			}
		}
		if proxy := strings.TrimSpace(primary.ProxyURL); proxy != "" {
			metadataCopy["proxy_url"] = proxy
		}
		virtuals = append(virtuals, &coreauth.Auth{
			ID:         buildGeminiVirtualID(primary.ID, projectID),
			Provider:   provider,
			Label:      fmt.Sprintf("%s [%s]", label, projectID),
			Status:     coreauth.StatusActive,
			Attributes: attrs,
			Metadata:   metadataCopy,
			ProxyURL:   primary.ProxyURL,
			Prefix:     primary.Prefix,
			CreatedAt:  primary.CreatedAt,
			UpdatedAt:  primary.UpdatedAt,
			Runtime:    geminicli.NewVirtualCredential(projectID, shared),
		})
	}
	return virtuals
}

func splitGeminiProjectIDs(metadata map[string]any) []string {
	raw, _ := metadata["project_id"].(string)
	seen := make(map[string]struct{})
	projects := make([]string, 0)
	for _, item := range strings.Split(raw, ",") {
		project := strings.TrimSpace(item)
		if project == "" {
			continue
		}
		if _, exists := seen[project]; exists {
			continue
		}
		seen[project] = struct{}{}
		projects = append(projects, project)
	}
	return projects
}

func buildGeminiVirtualID(baseID, projectID string) string {
	project := strings.TrimSpace(projectID)
	if project == "" {
		project = "project"
	}
	replacer := strings.NewReplacer("/", "_", "\\", "_", " ", "_")
	return fmt.Sprintf("%s::%s", baseID, replacer.Replace(project))
}

// resolveSynthesizedFileAuthKind resolves the canonical auth_kind for a
// file-backed credential, defaulting to OAuth when none is detected.
// Unrecognized non-empty auth_kind attributes (such as setup_token) return
// empty so ApplyAuthExcludedModelsMeta leaves them intact.
func resolveSynthesizedFileAuthKind(auth *coreauth.Auth) string {
	return coreauth.ResolveFileAuthKind(auth)
}

func fileRelativeAuthID(authDir, fullPath string) string {
	id := fullPath
	if trimmedDir := strings.TrimSpace(authDir); trimmedDir != "" {
		if rel, errRel := filepath.Rel(trimmedDir, fullPath); errRel == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			id = rel
		} else {
			cleanDir := filepath.Clean(trimmedDir)
			cleanPath := filepath.Clean(fullPath)
			if !filepath.IsAbs(cleanDir) {
				if absDir, errAbs := filepath.Abs(cleanDir); errAbs == nil {
					cleanDir = absDir
				}
			}
			if !filepath.IsAbs(cleanPath) {
				if absPath, errAbs := filepath.Abs(cleanPath); errAbs == nil {
					cleanPath = absPath
				}
			}
			if relAbs, errRelAbs := filepath.Rel(cleanDir, cleanPath); errRelAbs == nil && relAbs != "" && relAbs != "." && relAbs != ".." && !strings.HasPrefix(relAbs, ".."+string(filepath.Separator)) {
				id = relAbs
			} else if evalDir, evalPath := evalSynthesizerPathSymlinks(cleanDir), evalSynthesizerPathSymlinks(cleanPath); evalDir != "" && evalPath != "" {
				if relEval, errRelEval := filepath.Rel(evalDir, evalPath); errRelEval == nil && relEval != "" && relEval != "." && relEval != ".." && !strings.HasPrefix(relEval, ".."+string(filepath.Separator)) {
					id = relEval
				}
			}
		}
	}
	if runtime.GOOS == "windows" {
		id = strings.ToLower(id)
	}
	return id
}

func evalSynthesizerPathSymlinks(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if real, errEval := filepath.EvalSymlinks(path); errEval == nil && strings.TrimSpace(real) != "" {
		return filepath.Clean(real)
	}
	if parent, errParent := filepath.EvalSymlinks(filepath.Dir(path)); errParent == nil && strings.TrimSpace(parent) != "" {
		return filepath.Clean(filepath.Join(parent, filepath.Base(path)))
	}
	return filepath.Clean(path)
}

type defaultAuthDirMultiParser interface {
	ParseAuthsWithDefaultAuthDir(context.Context, pluginapi.AuthParseRequest, string) ([]*coreauth.Auth, bool, error)
}

func parsePluginFileAuths(parser PluginAuthParser, req pluginapi.AuthParseRequest, defaultAuthDir string) ([]*coreauth.Auth, bool, error) {
	if parser == nil {
		return nil, false, nil
	}
	if dirParser, ok := parser.(defaultAuthDirMultiParser); ok {
		return dirParser.ParseAuthsWithDefaultAuthDir(context.Background(), req, defaultAuthDir)
	}
	if multiParser, ok := parser.(PluginMultiAuthParser); ok {
		return multiParser.ParseAuths(context.Background(), req)
	}
	auth, handled, errParse := parser.ParseAuth(context.Background(), req)
	if errParse != nil || !handled || auth == nil {
		return nil, handled, errParse
	}
	return []*coreauth.Auth{auth}, true, nil
}

func compactPluginAuths(auths []*coreauth.Auth) []*coreauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := auths[:0]
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if errWeight := coreauth.ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		out = append(out, auth)
	}
	return out
}

// ExtractExcludedModelsFromMetadata preserves lenient parsing for existing management callers.
func ExtractExcludedModelsFromMetadata(metadata map[string]any) ([]string, error) {
	return sdkauth.ExtractExcludedModelsFromMetadata(metadata)
}
