package chatgpt

import (
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

// A login can belong to several workspaces. An access token bound to a
// workspace wins. An ID token can fill missing claims, not change that
// binding or lend a paid plan from a different workspace.
func claimsIdentity(tokens ...string) provider.AccountIdentity {
	var out provider.AccountIdentity
	for _, token := range tokens {
		if token == "" {
			continue
		}
		claims := tokenClaims(token)
		auth, _ := claims["https://api.openai.com/auth"].(map[string]any)
		profile, _ := claims["https://api.openai.com/profile"].(map[string]any)
		user := provider.FirstNonEmptyFailure(aiString(auth, "chatgpt_user_id", "user_id"), aiString(claims, "chatgpt_user_id"))
		id := provider.FirstNonEmptyFailure(aiString(auth, "chatgpt_account_id"), aiString(claims, "chatgpt_account_id"))
		if out.UserID != "" && user != "" && user != out.UserID || out.TeamID != "" && id != "" && id != out.TeamID {
			continue
		}
		out.UserID = provider.FirstNonEmptyFailure(out.UserID, user)
		out.Email = provider.FirstNonEmptyFailure(out.Email, aiString(profile, "email"), aiString(claims, "email"))
		plan := normalizePlan(provider.FirstNonEmptyFailure(aiString(auth, "chatgpt_plan_type"), aiString(claims, "chatgpt_plan_type")))
		if out.TeamID == "" && id != "" {
			out.TeamID = id
			out.Plan = plan
		} else if out.TeamID == id && out.Plan == "" {
			out.Plan = plan
		}
	}
	return out
}

func normalizePlan(plan string) string {
	plan = strings.ToLower(strings.TrimSpace(plan))
	switch plan {
	case "chatgptpromaxplan", "pro_max", "pro-max", "pro max", "chatgpt_pro_max":
		return "promax"
	case "chatgptproplan", "chatgpt_pro":
		return "pro"
	case "chatgptplusplan", "chatgpt_plus":
		return "plus"
	case "chatgptteamplan", "chatgpt_team", "chatgpt-team":
		return "team"
	case "chatgptbusinessplan", "chatgpt_business", "chatgpt-business":
		return "business"
	default:
		return plan
	}
}

// Never infer a workspace from its subscription level. A supplied account ID
// must match the catalog; otherwise only the upstream default is eligible.
func workspaceIdentity(catalog map[string]any, wanted string) (string, string) {
	read := func(key string) (string, string) {
		entry, _ := catalog[key].(map[string]any)
		acct, _ := entry["account"].(map[string]any)
		if acct == nil {
			acct = entry
		}
		id := aiString(acct, "account_id", "id")
		if id == "" && key != "default" && acct != nil {
			id = key
		}
		return id, normalizePlan(provider.FirstNonEmptyFailure(aiString(acct, "plan_type", "chatgpt_plan_type"), aiString(entry, "plan_type")))
	}
	if wanted != "" {
		if id, plan := read(wanted); id == wanted {
			return id, plan
		}
		for key := range catalog {
			if id, plan := read(key); id == wanted {
				return id, plan
			}
		}
		return "", ""
	}
	if _, ok := catalog["default"]; ok {
		return read("default")
	}
	if len(catalog) == 1 {
		for key := range catalog {
			return read(key)
		}
	}
	return "", ""
}

// Use the same identity for display, model admission, quota and inference.
func effectiveWorkspace(credential account.Credential, c credentials) (string, string) {
	if c.WorkspaceID != "" || c.WorkspacePlan != "" {
		return c.WorkspaceID, c.WorkspacePlan
	}
	return resolveWorkspace(claimsIdentity(c.AccessToken, c.IDToken), credential.TeamID, credential.Plan)
}

func resolveWorkspace(claims provider.AccountIdentity, id, plan string) (string, string) {
	// A scoped value beats one with no workspace. Never fall back to
	// another workspace's plan when the login changed.
	if claims.TeamID != "" && claims.TeamID != id {
		return claims.TeamID, claims.Plan
	}
	if claims.TeamID == "" && id != "" && plan != "" {
		return id, normalizePlan(plan)
	}
	return id, normalizePlan(provider.FirstNonEmptyFailure(claims.Plan, plan))
}
