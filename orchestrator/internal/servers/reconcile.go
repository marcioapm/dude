package servers

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marciomartins/dude/orchestrator/internal/ledger"
	"github.com/marciomartins/dude/orchestrator/internal/lux"
)

// reconcileServers makes a wakeable preview's lux servers what the
// project's recipes say now, before lux next starts them (createServers on
// declare, wakeClaimed on every wake):
//
//   - a server whose recipe's lux input (Recipe.Input) differs from what lux
//     has (GET /v1/servers by the dude.preview label) is PATCHed with the
//     fields that differ;
//   - an autostart recipe with no server gets one;
//   - a server whose recipe was removed, or no longer starts in previews,
//     is deleted. With none left the preview ends: there is nothing to open;
//   - every server's env carries DUDE_SERVER_URL_<NAME> for each server the
//     preview keeps, itself included (serverURLs, withServerURLs), at the
//     address lux reports: its valid url, else its complete hostname; a
//     server lux reports only a bare label for is left out (serverAddress).
//     Addresses are known only once every server
//     exists, so the PATCHes come after the creates: a server just created
//     is PATCHed once in the same pass, before any Run starts it.
//
// No server is deleted to be recreated: lux patches every field Input sets
// (port, command, workdir, env); the name, the one field it cannot, is the
// server's identity here, so a renamed recipe is a delete and a create.
// Secrets are not part of a server: a resume or a submit sends them.
//
// done: the preview was failed or ended here, and the caller does nothing
// more with it. urls are the DUDE_SERVER_URL_* vars every kept server was
// told (serverURLs): submitWoken also puts them in the new Run's env.
func (p *Previews) reconcileServers(ctx context.Context, r wakeRun) (done bool, urls map[string]string, err error) {
	var recipes []Recipe
	var settings PreviewSettings
	// Every server dude recorded for the preview, gone ones too: one lux
	// lost (attachAll, the feed) is not made again here.
	var recorded []recordedServer
	var servedOnce bool
	of := PreviewOf{TaskID: r.TaskID, ProjectID: r.ProjectID, Branch: r.Branch}
	if err := p.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		var err error
		if recipes, err = LoadRecipes(ctx, tx, r.ProjectID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(p.key_prefix || '-' || t.number, ''), p.slug, r.preview_ready_at IS NOT NULL
			FROM runs r JOIN projects p ON p.id = r.project_id LEFT JOIN tasks t ON t.id = r.task_id
			WHERE r.id = $1`, r.ID).Scan(&of.TaskKey, &of.ProjectSlug, &servedOnce); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT name, lux_server_id, deleted_at IS NULL FROM preview_servers WHERE run_id = $1`, r.ID)
		if err != nil {
			return err
		}
		if recorded, err = pgx.CollectRows(rows, pgx.RowToStructByPos[recordedServer]); err != nil {
			return err
		}
		return loadSettings(ctx, tx, r.ProjectID, &settings)
	}); err != nil {
		return false, nil, err
	}
	// What lux has of them, by id: what each recipe is compared with. A
	// first declare has nothing to compare (createServer looks for its own).
	var inLux []lux.TenantServer
	if r.Status != "pending" || slices.ContainsFunc(recorded, func(s recordedServer) bool { return s.Live }) {
		var err error
		if inLux, err = p.Lux.ListServers(ctx, "", "dude.preview="+r.ID); err != nil {
			return false, nil, err
		}
	}
	byID := map[string]lux.TenantServer{}
	for _, ts := range inLux {
		byID[ts.ID] = ts
	}
	primary, err := p.primaryRepoName(ctx, r)
	if err != nil {
		return false, nil, err
	}
	wanted := map[string]bool{}
	for _, rc := range recipes {
		wanted[rc.Name] = rc.Autostart
	}
	timeout := wakeTimeout(settings, servedOnce)
	kept, dropped := 0, 0
	for _, sv := range recorded {
		switch {
		case !sv.Live:
		case !wanted[sv.Name]:
			if err := p.dropServer(ctx, r, sv.LuxID); err != nil {
				return false, nil, err
			}
			dropped++
		default:
			kept++
		}
	}
	// The servers lux has for the preview that dude had no row of and no
	// recipe wants: a delete in dropServer that did not reach lux. One
	// dropped above is in recorded, so it is not deleted twice; one a
	// recipe wants is adopted instead (createServer). A declare is not
	// claimed, so another orchestrator may be creating servers: leftovers
	// wait for a claimed wake or endInLux.
	if r.Status != "pending" {
		for _, ts := range byID {
			if wanted[ts.Name] || slices.ContainsFunc(recorded, func(s recordedServer) bool { return s.LuxID == ts.ID }) {
				continue
			}
			if err := p.Lux.DeleteServer(ctx, ts.ID); err != nil && !lux.IsNotFound(err) {
				return false, nil, err
			}
		}
	}
	// A refusal no retry changes fails the preview, as lux's answer to a
	// submit does.
	refused := func(name string, err error) (bool, map[string]string, error) {
		if le, ok := lux.AsError(err); ok && !le.Retryable() {
			return true, nil, p.fail(ctx, r.previewRun, fmt.Sprintf("lux refused preview server %s: %s", name, le.Message))
		}
		return false, nil, err
	}
	// First every autostart recipe's server exists (created when it has
	// none); then, with every hostname lux gave them known, each is made
	// what its recipe and its siblings' URLs say (serverURLs).
	type present struct {
		in  lux.ServerInput
		cur lux.TenantServer
	}
	var have []present
	// Every server the preview keeps, as lux has it: what each is told of
	// its siblings. One whose recipe lux would refuse is among them: left
	// as it is, not in have, but still served.
	var served []lux.TenantServer
	for _, rc := range recipes {
		if !rc.Autostart {
			continue
		}
		i := slices.IndexFunc(recorded, func(s recordedServer) bool { return s.Name == rc.Name })
		// The server lux has for the recipe, when dude's record of it is
		// live. One lux no longer has is left alone: its server.deleted
		// (the feed) ends the preview, and attachAll records it gone.
		var cur lux.TenantServer
		held := false
		if i >= 0 && recorded[i].Live {
			cur, held = byID[recorded[i].LuxID]
		}
		in, err := rc.Input(primary)
		if err != nil {
			p.Log.Warn("a preview server lux would refuse was left out", "run", r.ID, "server", rc.Name, "error", err)
			if held {
				served = append(served, cur)
			}
			continue
		}
		if i < 0 {
			if cur, held, err = p.addServer(ctx, r, of, in, settings, timeout); err != nil {
				return refused(rc.Name, err)
			}
			kept++
		}
		if held {
			have = append(have, present{in, cur})
			served = append(served, cur)
		}
	}
	urls = p.serverURLs(served)
	for _, s := range have {
		s.in.Env = withServerURLs(s.in.Env, urls)
		if err := p.updateServer(ctx, r, s.cur, s.in, timeout); err != nil {
			return refused(s.in.Name, err)
		}
	}
	if dropped > 0 && kept == 0 {
		// Its last server dropped: nothing is left to open, as when lux
		// deletes one (Feed.Apply).
		return true, nil, p.complete(ctx, r, "no server starts in previews", ledger.ActorSystem, r.ID)
	}
	return false, urls, nil
}

// recordedServer is a preview_servers row; Live: not marked deleted.
type recordedServer struct {
	Name, LuxID string
	Live        bool
}

// updateServer PATCHes the fields in which a preview server's recipe
// differs from what lux has (cur), its inject when it is not the overlay
// snippet commenting wants now (injectPatch), and its wake timeout when it
// is not timeout (wakeTimeoutPatch); nothing when none does. The timeout lux has
// then is recorded (preview_servers.wake_timeout_s). A server lux no
// longer has is left to the feed; a 409 (attached or detached meanwhile) is
// returned as an error that is not lux's refusal, so the wake is tried
// again.
func (p *Previews) updateServer(ctx context.Context, r wakeRun, cur lux.TenantServer, in lux.ServerInput, timeout time.Duration) error {
	var patch lux.PatchServer
	var changed []string
	if t := wakeTimeoutPatch(cur, timeout, time.Now()); t != nil {
		patch.WakeTimeout = t
		changed = append(changed, "wakeTimeout")
	}
	if cur.Port != in.Port {
		patch.Port = &in.Port
		changed = append(changed, "port")
	}
	if !slices.Equal(cur.Command, in.Command) {
		command := in.Command
		if command == nil {
			command = []string{} // lux: [] removes it
		}
		patch.Command = &command
		changed = append(changed, "command")
	}
	if cur.Workdir != in.Workdir {
		patch.Workdir = &in.Workdir
		changed = append(changed, "workdir")
	}
	// nil and empty are the same env: lux shows none as {}.
	if !maps.Equal(cur.Env, in.Env) {
		env := in.Env
		if env == nil {
			env = map[string]string{}
		}
		patch.Env = &env
		changed = append(changed, "env")
	}
	if inject := p.injectPatch(cur); inject != nil {
		patch.Inject = inject
		changed = append(changed, "inject")
	}
	if len(changed) == 0 {
		return p.recordWakeTimeout(ctx, r, cur)
	}
	// Names only: env values may be credentials.
	p.Log.Info("a preview server's recipe or wake timeout changed; updating it in lux", "run", r.ID, "server", in.Name, "fields", changed)
	got, err := p.Lux.PatchServer(ctx, cur.ID, patch)
	if le, ok := lux.AsError(err); ok {
		switch le.Status {
		case http.StatusNotFound:
			return nil
		case http.StatusConflict:
			return fmt.Errorf("patching lux server %s: %v", cur.ID, le)
		}
	}
	if err != nil {
		return err
	}
	return p.recordWakeTimeout(ctx, r, got)
}

// wakeTimeoutPatch is the wakeTimeout to PATCH onto a preview server so
// that it has want: nil when it has it already, or when want is shorter
// and a wake is open at now. lux measures an open wake from when it was
// asked for with the timeout the server has now (serverRow.wakeOpen), so
// shortening it then could turn a wake under way into "no answer"; it is
// shortened at a later sweep, once the wake is over. lux keeps
// wakeRequestedAt after the wake expired ("no answer") until the server is
// ready or detached, so only a request younger than the current timeout
// counts as open. Lengthening is always safe.
func wakeTimeoutPatch(cur lux.TenantServer, want time.Duration, now time.Time) *string {
	have := cur.WakeTimeoutDuration()
	open := cur.State == lux.SrvWaking || (cur.WakeRequestedAt != nil && now.Before(cur.WakeRequestedAt.Add(have)))
	if have == want || (want < have && open) {
		return nil
	}
	s := want.String()
	return &s
}

// recordWakeTimeout keeps the wake timeout lux reports for a preview
// server, so the sweep (wakeableSelect's timeouts_due) knows which servers
// to patch.
func (p *Previews) recordWakeTimeout(ctx context.Context, r wakeRun, sv lux.TenantServer) error {
	secs := int(sv.WakeTimeoutDuration() / time.Second)
	if secs <= 0 {
		return nil
	}
	return p.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE preview_servers SET wake_timeout_s = $3
			WHERE run_id = $1 AND lux_server_id = $2 AND wake_timeout_s IS DISTINCT FROM $3`, r.ID, sv.ID, secs)
		return err
	})
}

// applyWakeTimeouts updates only timeouts, not recipes, while a preview
// sleeps or runs. Recipe changes still wait for its next start.
func (p *Previews) applyWakeTimeouts(ctx context.Context, r wakeRun) error {
	var settings PreviewSettings
	var servedOnce bool
	if err := p.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		if err := loadSettings(ctx, tx, r.ProjectID, &settings); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT preview_ready_at IS NOT NULL FROM runs WHERE id = $1`, r.ID).Scan(&servedOnce)
	}); err != nil {
		return err
	}
	list, err := p.Lux.ListServers(ctx, "", "dude.preview="+r.ID)
	if err != nil {
		return err
	}
	want := wakeTimeout(settings, servedOnce)
	for _, cur := range list {
		if timeout := wakeTimeoutPatch(cur, want, time.Now()); timeout != nil {
			got, err := p.Lux.PatchServer(ctx, cur.ID, lux.PatchServer{WakeTimeout: timeout})
			if lux.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			cur = got
		}
		if err := p.recordWakeTimeout(ctx, r, cur); err != nil {
			return err
		}
	}
	return p.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE runs SET wake_timeouts_checked_at = now() WHERE id = $1`, r.ID)
		return err
	})
}

// dropServer deletes a preview server whose recipe is gone. Its row goes
// first, so the server.deleted lux then reports is of no preview's server
// and ends nothing (Feed.Apply); a delete in lux that fails leaves an
// orphan the next reconcile deletes, or endInLux when the preview ends.
func (p *Previews) dropServer(ctx context.Context, r wakeRun, id string) error {
	p.Log.Info("a preview server's recipe was removed or no longer starts in previews; deleting it", "run", r.ID, "server", id)
	if err := p.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM preview_servers WHERE run_id = $1 AND lux_server_id = $2`, r.ID, id)
		return err
	}); err != nil {
		return err
	}
	if err := p.Lux.DeleteServer(ctx, id); err != nil && !lux.IsNotFound(err) {
		return err
	}
	return nil
}

// addServer creates one preview server in lux and records it. Each is
// looked for among the preview's servers in lux first (createServer), so a
// create whose answer was lost is not made twice; a hostname another
// preview holds (409 hostname_taken) is chosen again once, salted with
// this preview's id.
//
// It returns the server the preview holds under in.Name, as lux has it,
// for reconcileServers to update (an adopted server, a create whose answer
// was lost or a leftover a recipe wants again, may be of an older recipe
// or timeout; every one lacks its siblings' URLs). found is false when the
// server recorded first by another orchestrator is no longer in lux.
func (p *Previews) addServer(ctx context.Context, r wakeRun, of PreviewOf, in lux.ServerInput, settings PreviewSettings, timeout time.Duration) (sv lux.TenantServer, found bool, err error) {
	sv, err = p.createServer(ctx, r, of, in, settings, timeout)
	if err != nil {
		return sv, false, err
	}
	var kept string
	if err := p.DB.InOrg(ctx, r.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO preview_servers (run_id, organization_id, name, lux_server_id, hostname, url)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (run_id, name) DO UPDATE SET name = preview_servers.name
			RETURNING lux_server_id`,
			r.ID, r.Org, in.Name, sv.ID, deref(sv.Hostname), sv.URL).Scan(&kept)
	}); err != nil {
		return sv, false, err
	}
	if kept == sv.ID {
		return sv, true, nil
	}
	// Another orchestrator recorded its own server for this one first: the
	// one made here is an orphan, deleted, and the recorded one is the
	// preview's (its hostname is what siblings are told).
	if err := p.Lux.DeleteServer(ctx, sv.ID); err != nil && !lux.IsNotFound(err) {
		return sv, false, err
	}
	theirs, err := p.Lux.GetServer(ctx, kept)
	if lux.IsNotFound(err) {
		return lux.TenantServer{}, false, nil
	}
	return theirs, err == nil, err
}

// serverURLEnv is the prefix of the env var that tells each server of a
// wakeable preview where a sibling (itself included) is served:
// DUDE_SERVER_URL_<NAME>=https://<hostname>.
const serverURLEnv = "DUDE_SERVER_URL_"

// ServerURLVar is the env var naming server name's public URL: the name
// upper-cased, '-' as '_'. A recipe's name (NamePattern) makes a valid env
// name of it.
func ServerURLVar(name string) string {
	return serverURLEnv + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// serverURLs are the DUDE_SERVER_URL_* vars of a preview whose servers lux
// has as list, one per server whose address lux reports (serverAddress).
// This applies in both full-domain and PreviewRelative modes: relative naming
// controls the name sent to lux, not whether lux's reported address is used.
func (p *Previews) serverURLs(list []lux.TenantServer) map[string]string {
	out := map[string]string{}
	for _, sv := range list {
		if address := serverAddress(sv); address != "" {
			out[ServerURLVar(sv.Name)] = address
		}
	}
	return out
}

// serverAddress is the public address of a server as lux reports it, "" when
// lux reports none dude can use:
//
//   - lux's url, when it is valid: https, a complete hostname
//     (completeHostname), an optional port (1-65535) and an optional path,
//     and no userinfo, query or fragment (not even an empty "?" or "#");
//   - otherwise https://<hostname>, when lux's hostname is complete;
//   - otherwise "": a bare label is a relative preview name whose suffix lux
//     owns, and dude never guesses it.
func serverAddress(sv lux.TenantServer) string {
	if raw := deref(sv.URL); validServerURL(raw) {
		return raw
	}
	if h := deref(sv.Hostname); completeHostname(h) {
		return "https://" + h
	}
	return ""
}

// validServerURL: raw is a valid server URL as serverAddress says.
func validServerURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "?#") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Opaque != "" || parsed.User != nil || !completeHostname(parsed.Hostname()) {
		return false
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return false
	}
	if port := parsed.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}

// completeHostname follows lux's preview contract: a relative preview is one
// DNS label, while a reported full hostname has the preview-domain suffix and
// therefore at least two valid DNS labels (a-z, A-Z, 0-9 and '-', 1-63, not
// starting or ending in '-'), 253 characters at most. dude does not append
// PreviewDomain to a bare label: lux owns the suffix, and it may not be
// configured here.
func completeHostname(h string) bool {
	if len(h) == 0 || len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// withServerURLs is a recipe's env with the preview's server URLs added; a
// name the recipe sets itself keeps the recipe's value. A
// DUDE_SERVER_URL_* the recipe does not set and urls has not (a sibling
// removed) is absent, so the PATCH of env differences takes it away.
func withServerURLs(env, urls map[string]string) map[string]string {
	if len(urls) == 0 {
		return env
	}
	out := maps.Clone(urls)
	maps.Copy(out, env)
	return out
}
