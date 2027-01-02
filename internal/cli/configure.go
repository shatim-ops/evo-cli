// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// orgProjectsURL lists the projects visible to the service account.
var orgProjectsURL = "https://organization.api.cloud.ru/v3/projects"

// orgClient reads the project list: the client of the Organization API
// (tools.OrgClient — one policy of 404 with the org tools, FB160-3), which
// repeats the GET on a dropped connection: one network blip made 'evo
// project list' fail at once (cloud-e2e readonly, 18.10.2026).
var orgClient = tools.OrgClient(60 * time.Second)

// Terminal access, replaceable in tests.
var (
	stdinIsTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }
	readPassword    = func() ([]byte, error) { return term.ReadPassword(int(os.Stdin.Fd())) }
	// saveTerminal returns a function that puts the terminal back as it is
	// now (echo on), for when Ctrl-C abandons a ReadPassword.
	saveTerminal = func() func() {
		fd := int(os.Stdin.Fd())
		st, err := term.GetState(fd)
		if err != nil {
			return func() {}
		}
		return func() { _ = term.Restore(fd, st) }
	}
)

const configureHelp = `Store a service account access key and a default project in a profile.

Interactively asks for the key ID and the secret (not echoed), checks them
against Cloud.ru IAM, then lists the projects the key can see and lets you
pick one (a single project is picked automatically), then the availability
zone for new VMs among the zones that take new resources (ru.AZ-2 offered
first; Enter keeps the zone shown). If the zone list cannot be read, the
step is skipped: set the zone later with --region.

--region sets the zone without the question: a name (ru.AZ-2) or a UUID;
the profile stores the UUID.

Non-interactive (CI, scripts) — the secret is read from stdin, never from a flag:
  printf '%s' "$SECRET" | evo configure --key-id KEY_ID --secret-stdin --project-id PROJECT_ID

Files (mode 0600, directory 0700; CLOUDRU_CONFIG_DIR overrides the directory):
  <user config dir>/evo/config.yaml        project_id, region, defaults
  <user config dir>/evo/credentials.yaml   key_id, secret, optional s3 section

Required access: the service account needs a project role that allows managing
Compute and VPC resources; listing projects also needs read access to the
organization (otherwise pass --project-id). Details:
https://github.com/shatim-ops/evo-cli/blob/main/docs/auth.md`

const configureHelpRU = `Сохранить ключ доступа сервисного аккаунта и проект по умолчанию в профиле.

В интерактивном режиме спрашивает Key ID и секрет (секрет не отображается),
проверяет их в IAM Cloud.ru, затем показывает проекты, которые видит ключ, и
предлагает выбрать один (единственный проект выбирается сам), затем — зону
доступности для новых ВМ из зон, которые принимают новые ресурсы (первой
предлагается ru.AZ-2; Enter оставляет показанную зону). Если список зон не
получен, шаг пропускается: зону можно задать позже флагом --region.

--region задаёт зону без вопроса: имя (ru.AZ-2) или UUID; в профиль
записывается UUID.

Без вопросов (CI, скрипты) — секрет читается из stdin, никогда из флага:
  printf '%s' "$SECRET" | evo configure --key-id KEY_ID --secret-stdin --project-id PROJECT_ID

Файлы (права 0600, каталог 0700; каталог меняет CLOUDRU_CONFIG_DIR):
  <каталог настроек>/evo/config.yaml        project_id, region, умолчания
  <каталог настроек>/evo/credentials.yaml   key_id, secret, необязательная секция s3

Нужные права: сервисному аккаунту нужна роль в проекте, разрешающая управлять
ресурсами Compute и VPC; для списка проектов — ещё и чтение организации
(иначе передайте --project-id). Подробнее:
https://github.com/shatim-ops/evo-cli/blob/main/docs/auth.md`

func newConfigureCmd() *cobra.Command {
	var opts configureOptions
	cmd := &cobra.Command{
		Use:   "configure",
		Short: i18n.T("Set up credentials, the default project and zone for a profile", "Ключ доступа, проект и зона по умолчанию для профиля"),
		Long:  i18n.T(configureHelp, configureHelpRU),
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := output.New(flagJSON, flagNoColor)
			con := newConsole(os.Stdin, printer.ErrWriter(), !opts.secretStdin && stdinIsTerminal())
			return runConfigure(cmd.Context(), opts, con, printer)
		},
	}
	cmd.Flags().StringVar(&opts.keyID, "key-id", "", i18n.T("Access key ID of the service account", "Key ID ключа доступа сервисного аккаунта"))
	cmd.Flags().BoolVar(&opts.secretStdin, "secret-stdin", false, i18n.T("Read the secret from the first line of stdin (non-interactive)",
		"Прочитать секрет из первой строки stdin (без вопросов)"))
	cmd.Flags().StringVar(&opts.projectID, "project-id", "", i18n.T("Cloud.ru project UUID (skips the project list)",
		"UUID проекта Cloud.ru (без выбора из списка)"))
	cmd.Flags().StringVar(&opts.region, "region", "", i18n.T("Default availability zone for the profile: a name (ru.AZ-2) or a UUID; the UUID is stored",
		"Зона доступности по умолчанию для профиля: имя (ru.AZ-2) или UUID; сохраняется UUID"))
	noEmptyScope(cmd.Flags())

	cmd.AddCommand(newConfigureContextCmd(), newConfigureListCmd(), newConfigureDeleteCmd(), newConfigureS3Cmd())
	return cmd
}

type configureOptions struct {
	keyID       string
	secretStdin bool
	projectID   string
	region      string
}

// console reads answers from the user; prompts go to stderr.
type console struct {
	in          *bufio.Reader
	out         io.Writer
	interactive bool
}

func newConsole(in io.Reader, out io.Writer, interactive bool) *console {
	return &console{in: bufio.NewReader(in), out: out, interactive: interactive}
}

// readLine counts bytes before trimming, excluding LF or CRLF. A zero
// limit leaves ordinary interactive answers unrestricted.
func (c *console) readLine(ctx context.Context, maxBytes int) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var line strings.Builder
		for ctx.Err() == nil {
			b, err := c.in.ReadByte()
			if b == '\n' || (err == io.EOF && line.Len() > 0) {
				break
			}
			if err != nil {
				ch <- result{"", err}
				return
			}
			if maxBytes > 0 && line.Len() == maxBytes {
				// Only CR can still be part of a terminator. Otherwise
				// reject immediately, even if the pipe stays open.
				if b == '\r' {
					if next, err := c.in.ReadByte(); err == nil && next == '\n' {
						break
					}
				}
				ch <- result{"", &config.FileTooLargeError{MaxBytes: int64(maxBytes)}}
				return
			}
			line.WriteByte(b)
		}
		ch <- result{strings.TrimSpace(line.String()), nil}
	}()
	select {
	case r := <-ch:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return r.line, r.err
	case <-ctx.Done():
		fmt.Fprintln(c.out)
		return "", ctx.Err()
	}
}

func (c *console) ask(ctx context.Context, prompt string) (string, error) {
	fmt.Fprint(c.out, prompt)
	return c.readLine(ctx, 0)
}

// askSecret reads one line without echo and returns it as typed (without
// the Enter that ends it): how to normalise it is the caller's choice.
// configure trims the spaces a pasted key brings; a secret flag keeps
// them, as its file does (secretText).
func (c *console) askSecret(ctx context.Context, prompt string) (string, error) {
	fmt.Fprint(c.out, prompt)
	restore := saveTerminal()
	type result struct {
		b   []byte
		err error
	}
	ch := make(chan result, 1)
	read := readPassword // the goroutine may outlive this call
	go func() {
		b, err := read()
		ch <- result{b, err}
	}()
	select {
	case r := <-ch:
		fmt.Fprintln(c.out)
		if r.err != nil {
			return "", r.err
		}
		if len(r.b) > secretLimit {
			return "", &config.FileTooLargeError{MaxBytes: secretLimit}
		}
		return string(r.b), nil
	case <-ctx.Done():
		// ReadPassword turned echo off and will never restore it: the
		// process exits first.
		restore()
		fmt.Fprintln(c.out)
		return "", ctx.Err()
	}
}

func runConfigure(ctx context.Context, opts configureOptions, con *console, printer *output.Printer) error {
	name, _ := config.ProfileName(flagProfile)
	if err := config.ValidateProfileName(name); err != nil {
		return err
	}
	if config.Dir() == "" {
		return config.NoConfigDir()
	}
	prof, creds, _, err := config.LoadProfile(name)
	if err != nil {
		return err
	}
	if con.interactive {
		fmt.Fprintf(con.out, i18n.T("Configuring profile %q in %s\n", "Настройка профиля %q в %s\n"), name, config.Dir())
	}
	// No terminal and no flag at all: nothing to change. With a stored key
	// this used to re-save the profile unchanged and answer «Профиль
	// сохранён» with exit 0 — in CI a forgotten --secret-stdin went
	// unnoticed (QA r4 Q11). --project-id or --region alone still update
	// just them with the stored key.
	if !con.interactive && !opts.secretStdin && opts.keyID == "" && opts.projectID == "" && opts.region == "" {
		return errNeedKey()
	}
	// Before the key is asked for: a word typed for the project ID was
	// saved and every later command failed on it (first real run, v1.0.1).
	if opts.projectID != "" && !looksLikeUUID(opts.projectID) {
		return errNotProjectUUID(opts.projectID)
	}

	// Key ID.
	keyID := opts.keyID
	if keyID == "" && con.interactive {
		prompt := i18n.T("Access key ID: ", "Key ID: ")
		if creds.KeyID != "" {
			prompt = i18n.Tf("Access key ID [%s]: ", "Key ID [%s]: ", config.MaskKeyID(creds.KeyID))
		}
		if keyID, err = con.ask(ctx, prompt); err != nil {
			return fmt.Errorf(i18n.T("read key ID: %w", "чтение Key ID: %w"), err)
		}
	}
	if keyID == "" {
		keyID = creds.KeyID
	}

	// Secret.
	var secret string
	switch {
	case opts.secretStdin:
		if secret, err = con.readLine(ctx, secretLimit); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if stderrors.Is(err, config.ErrFileTooLarge) {
				return clerrors.New(clerrors.CodeConfigInvalid,
					i18n.Tf("--secret-stdin: the first line exceeds %d bytes", "--secret-stdin: первая строка длиннее %d байт", secretLimit), "")
			}
			// A reader error may contain input bytes. Keep it out of --verbose.
			return clerrors.New(clerrors.CodeConfigInvalid, i18n.T("no secret on stdin", "в stdin нет секрета"),
				i18n.T("Pipe the secret into 'evo configure --secret-stdin'", "Подайте секрет на stdin: printf '%s' \"$SECRET\" | evo configure --secret-stdin"))
		}
	case con.interactive:
		prompt := i18n.T("Secret: ", "Секрет: ")
		if creds.Secret != "" && keyID == creds.KeyID {
			prompt = i18n.T("Secret [keep current]: ", "Секрет [Enter — оставить текущий]: ")
		}
		if secret, err = con.askSecret(ctx, prompt); err != nil {
			return fmt.Errorf(i18n.T("read secret: %w", "чтение секрета: %w"), err)
		}
		// Trimmed as readLine trims the key ID and --secret-stdin: an
		// access key has no spaces, a paste often brings some.
		secret = strings.TrimSpace(secret)
	}
	if secret == "" && keyID == creds.KeyID {
		secret = creds.Secret
	}
	if keyID == "" || secret == "" {
		return errNeedKey()
	}

	// Check the key with IAM itself: a cached token of the same key ID
	// proves nothing about this secret. Keep the token for the next commands.
	provider := auth.NewIAMProvider(auth.Credentials{KeyID: keyID, Secret: secret}, httpClient, nil)
	tok, err := provider.Token(ctx)
	if err != nil {
		return keyCheckError(err)
	}
	_ = auth.FileCache{Path: config.TokenCachePath(name)}.Store(auth.CacheKey(auth.Credentials{KeyID: keyID, Secret: secret}), tok)

	projectID := opts.projectID
	if projectID == "" {
		if projectID, err = chooseProject(ctx, tok.Value, prof.ProjectID, con, printer); err != nil {
			return err
		}
	}

	prof.ProjectID = projectID
	if prof.Region, err = configureRegion(ctx, opts.region, prof.Region, zoneEngine(provider, projectID, printer), con); err != nil {
		return err
	}
	creds.ForKey(keyID, secret)
	if dryRunWrite(ctx, confirm.Preview{Action: "configure",
		Summary: i18n.Tf("save the key %s to the profile %q", "сохранить ключ %s в профиль %q", config.MaskKeyID(keyID), name),
		Details: map[string]any{"profile": name, "key_id": config.MaskKeyID(keyID), "project_id": prof.ProjectID, "region": prof.Region}}) {
		return nil
	}
	if err := config.SaveProfile(name, prof, creds); err != nil {
		return err
	}

	if printer.IsJSON() {
		return printer.JSON(map[string]any{
			"profile":    name,
			"key_id":     config.MaskKeyID(keyID),
			"project_id": projectID,
			"config_dir": config.Dir(),
		})
	}
	printer.Success(i18n.Tf("Profile %q saved to %s", "Профиль %q сохранён в %s", name, config.Dir()))
	if name != config.DefaultProfile {
		printer.Hint(i18n.Tf("Use it with --profile %s or CLOUDRU_PROFILE=%s", "Выбирается флагом --profile %s или CLOUDRU_PROFILE=%s", name, name))
	}
	return nil
}

// errNeedKey is the error of a configure without a key to store.
func errNeedKey() error {
	return clerrors.New(clerrors.CodeConfigInvalid, i18n.T("key ID and secret are required", "нужны Key ID и секрет"),
		i18n.T("Run 'evo configure' in a terminal, or pass --key-id and --secret-stdin (--project-id or --region alone change only them)",
			"Запустите 'evo configure' в терминале или передайте --key-id и --secret-stdin (--project-id или --region без них меняют только проект или зону)"))
}

type orgProject struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// listProjects calls the Organization API with an IAM token and reads
// every page (#98): the answer carries next_page_token, the next request
// sends page_token (api.op.v3.yaml).
func listProjects(ctx context.Context, token string) ([]orgProject, error) {
	var all []orgProject
	// An empty page ends the list of the Organization API (IAM-10).
	err := pager.AllUntilEmpty("organization: projects", pager.MaxPages, func(pageToken string) (string, int, error) {
		page, next, err := listProjectsPage(ctx, token, pageToken)
		all = append(all, page...)
		return next, len(page), err
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// listProjectsPage reads one page of the project list.
func listProjectsPage(ctx context.Context, token, pageToken string) ([]orgProject, string, error) {
	u := orgProjectsURL
	if pageToken != "" {
		u += "?page_token=" + url.QueryEscape(pageToken)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	clerrors.RegisterProcessSecret(token)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := orgClient.Do(req)
	if err != nil {
		return nil, "", clerrors.Wrap(clerrors.CodeAPIUnreachable, i18n.T("failed to reach the Organization API", "Organization API недоступен"),
			clerrors.NetworkHint(err, i18n.T("Check your network connection, or pass --project-id", "Проверьте сеть или передайте --project-id")), err)
	}
	defer resp.Body.Close()
	// Keep the original cap on error details. Successful pages have no size cap here.
	var limit int64
	if resp.StatusCode >= 400 {
		limit = 64 << 10
	}
	body, status, err := httpretry.ReadAPIResponse(req, resp, limit)
	if err != nil {
		return nil, "", err
	}
	err = pager.PageStatus(status, body, pageToken != "", func(status int, body []byte) error {
		code := clerrors.CodeAPIError
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			code = clerrors.CodeAuthFailed
		}
		msg := i18n.Tf("listing projects failed with status %d", "не удалось получить список проектов: статус %d", resp.StatusCode)
		clean := clerrors.SanitizeCloudBodyWithExtra(string(body), token)
		if clerrors.IsOmittedBody(clean) {
			msg += ": " + clean
		} else {
			var apiErr struct {
				Message string `json:"message"`
			}
			if json.Unmarshal([]byte(clean), &apiErr) == nil && apiErr.Message != "" {
				msg += ": " + clerrors.SanitizeCloudBodyWithExtra(apiErr.Message, token)
			}
		}
		// Observed 2026-10-14: for a service account the API answers
		// 400 "(user_id) is invalid argument: user not found".
		return clerrors.New(code, msg,
			i18n.T("The Organization API may not list projects for this key; pass --project-id (find it in the Cloud.ru console)",
				"Organization API может не отдавать список проектов для этого ключа; передайте --project-id (он есть в консоли Cloud.ru)"))
	})
	if err != nil {
		return nil, "", err
	}
	projects, next, err := pager.ObjectPage[orgProject](body, "projects", "next_page_token")
	if err != nil {
		return nil, "", err
	}
	for _, project := range projects {
		if strings.TrimSpace(project.ID) == "" {
			return nil, "", pager.Incomplete(i18n.T("project without an ID", "проект без ID"))
		}
	}
	return projects, next, nil
}

// chooseProject picks the project for the profile: the only one, the
// user's choice, or the current one when it is still in the list.
func chooseProject(ctx context.Context, token, current string, con *console, printer *output.Printer) (string, error) {
	projects, err := listProjects(ctx, token)
	if err != nil {
		if !con.interactive {
			if current != "" {
				// Re-running configure to rotate the key keeps the project.
				printer.Warning(i18n.Tf("%s; keeping project %s", "%s; проект остаётся прежним: %s", projectListText(err), current))
				verboseCause(printer, err)
				return current, nil
			}
			return "", err
		}
		fmt.Fprintln(con.out, projectListText(err)+i18n.T(
			". Enter the project UUID: it is in the Cloud.ru console, in the project details.",
			". Введите UUID проекта: он в консоли Cloud.ru, в сведениях о проекте."))
		verboseCause(printer, err)
		return askProjectID(ctx, con, current)
	}

	switch {
	case len(projects) == 1:
		p := projects[0]
		if !printer.IsJSON() {
			fmt.Fprintf(con.out, i18n.T("Using project %s (%s)\n", "Проект: %s (%s)\n"), output.SanitizeCell(p.Name), output.SanitizeCell(p.ID))
		}
		return p.ID, nil
	case len(projects) == 0:
		if !con.interactive {
			return "", clerrors.New(clerrors.CodeConfigInvalid, i18n.T("the key sees no projects", "ключ не видит ни одного проекта"),
				i18n.T("Pass --project-id, or grant the service account access to a project",
					"Передайте --project-id или выдайте сервисному аккаунту доступ к проекту"))
		}
		fmt.Fprintln(con.out, i18n.T("The key sees no projects.", "Ключ не видит ни одного проекта."))
		return askProjectID(ctx, con, current)
	}

	if !con.interactive {
		for _, p := range projects {
			if p.ID == current {
				return current, nil
			}
		}
		ids := make([]string, len(projects))
		for i, p := range projects {
			ids[i] = strconv.Quote(p.ID) + " (" + output.SanitizeCell(p.Name) + ")"
		}
		return "", clerrors.New(clerrors.CodeConfigInvalid, i18n.T("several projects available, none selected",
			"доступно несколько проектов, ни один не выбран"),
			i18n.T("Pass --project-id, one of: ", "Передайте --project-id, один из: ")+strings.Join(ids, ", "))
	}

	def := 0
	fmt.Fprintln(con.out, i18n.T("Projects:", "Проекты:"))
	for i, p := range projects {
		mark := " "
		if p.ID == current {
			mark, def = "*", i+1
		}
		fmt.Fprintf(con.out, " %s%2d) %s  %s\n", mark, i+1, output.SanitizeCell(p.ID), output.SanitizeCell(p.Name))
	}
	for {
		prompt := i18n.T("Choose a project (number or ID): ", "Выберите проект (номер или ID): ")
		if def > 0 {
			prompt = i18n.Tf("Choose a project (number or ID) [%d]: ", "Выберите проект (номер или ID) [%d]: ", def)
		}
		ans, err := con.ask(ctx, prompt)
		if err != nil {
			return "", fmt.Errorf(i18n.T("read project: %w", "чтение проекта: %w"), err)
		}
		if ans == "" && def > 0 {
			return projects[def-1].ID, nil
		}
		if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(projects) {
			return projects[n-1].ID, nil
		}
		for _, p := range projects {
			if ans == p.ID {
				return p.ID, nil
			}
		}
		fmt.Fprintln(con.out, i18n.T("Not in the list, try again.", "Такого нет в списке, попробуйте ещё раз."))
	}
}

// projectListText says calmly why there is no project list. The key is
// already checked by then: a refusal of the Organization API is how Cloud.ru
// answers a project's service account (400 "user not found"), not a broken
// key, and the raw error scared the first real user (v1.0.1). The error
// itself is shown with --verbose.
func projectListText(err error) string {
	if clerrors.Reason(err) == clerrors.CodeAPIUnreachable {
		return i18n.T("The project list could not be fetched: the Organization API is unreachable",
			"Список проектов не получен: Organization API недоступен")
	}
	return i18n.T("The project list is not available to this key — this is how Cloud.ru answers a project's service account",
		"Список проектов этому ключу недоступен — так Cloud.ru отвечает сервисным аккаунтам проекта")
}

// verboseCause prints the error behind a calm message with --verbose.
func verboseCause(printer *output.Printer, err error) {
	if flagVerbose {
		printer.Hint(i18n.Tf("cause: %v", "причина: %v", err))
	}
}

// errNotProjectUUID refuses a project ID that is not a UUID.
func errNotProjectUUID(id string) error {
	return clerrors.New(clerrors.CodeConfigInvalid,
		i18n.T("the project ID is not a UUID", "ID проекта — не UUID"),
		notProjectUUIDHint())
}

func notProjectUUIDHint() string {
	return i18n.T("A project ID looks like 00000000-0000-4000-8000-000000000001: find it in the Cloud.ru console, in the project details. 'evo project use' also takes a project name.",
		"ID проекта выглядит так: 00000000-0000-4000-8000-000000000001 — он в консоли Cloud.ru, в сведениях о проекте. 'evo project use' принимает и имя проекта.")
}

// zoneLookupTimeout bounds the reads of the zone step of configure (the
// zone list, the project's subnets): a slow API must not hold the setup.
const zoneLookupTimeout = 20 * time.Second

// zoneEngine is the engine of the zone step: the key configure has just
// checked (its IAM provider keeps the token) and the project chosen. The
// profile is not saved yet, so the engine of the configuration
// (toolEngine) would have neither.
func zoneEngine(provider auth.TokenProvider, projectID string, printer *output.Printer) *engine.Engine {
	cloud := provision.NewCloudRuAdapter(httpClient, tools.ComputeBaseURL)
	cloud.SetTokenSource(func(ctx context.Context) (string, error) {
		tok, err := provider.Token(ctx)
		return tok.Value, err
	})
	return &engine.Engine{Config: config.Config{ProjectID: projectID}, Auth: provider, Cloud: cloud, Printer: printer}
}

// configureZones lists the zones with the tool of 'evo vm zones'
// (list_zones: a command calls its tool, spec REQ-4) on the engine of the
// zone step, within zoneLookupTimeout.
func configureZones(ctx context.Context, eng *engine.Engine) ([]*provision.AvailabilityZone, error) {
	ctx, cancel := context.WithTimeout(ctx, zoneLookupTimeout)
	defer cancel()
	reg := tools.New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	reg.SetStateDir(eng.StateDir)
	t, ok := reg.Lookup("list_zones")
	if !ok {
		return nil, stderrors.New(i18n.T("no tool list_zones", "инструмент list_zones недоступен"))
	}
	if flagDryRun {
		ctx = tools.WithCaller(ctx, &tools.Caller{DryRun: true})
	}
	text, isErr := t.Handler(ctx, map[string]any{})
	if isErr {
		return nil, toolError(text, toolHints{})
	}
	var answer struct {
		Zones []*provision.AvailabilityZone `json:"zones"`
	}
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return nil, err
	}
	return answer.Zones, nil
}

// configureRegion is the zone the profile keeps, by its UUID: --region, a
// name (ru.AZ-2) resolved by the zone list as evo vm create resolves it
// (provision.ResolveZone), a UUID as given without a read, as before; on a
// terminal without --region, the zone the person picks (askZone); else the
// current one. Non-interactive configure without --region does not touch
// the zone.
func configureRegion(ctx context.Context, flag, current string, eng *engine.Engine, con *console) (string, error) {
	switch {
	case flag != "" && looksLikeUUID(flag):
		return flag, nil
	case flag != "":
		zones, err := configureZones(ctx, eng)
		if err != nil {
			return "", clerrors.Prefix(i18n.Tf("--region %s: list zones: ", "--region %s: список зон: ", output.SanitizeCell(flag)), err)
		}
		z, err := provision.ResolveZone(zones, flag)
		if err != nil {
			return "", err
		}
		return z.ID, nil
	case con.interactive:
		return askZone(ctx, eng, current, con)
	}
	return current, nil
}

// askZone asks for the zone of new VMs among the zones evo init offers
// (engine.ZoneChoices: open for new resources, a zone with a subnet of the
// project first, ru.AZ-2 among them). Enter takes the current zone, else
// the first offered: the placement is shown and confirmed, never picked
// silently (owner's decision, dogfood 1.2.0: a profile without a zone made
// the help's 'evo vm create' fail). A zone list that cannot be read (the
// network, the key's role) skips the step with one line on how to set the
// zone later: the key and the project are saved all the same.
func askZone(ctx context.Context, eng *engine.Engine, current string, con *console) (string, error) {
	zones, err := configureZones(ctx, eng)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || len(zones) == 0 {
		fmt.Fprintln(con.out, i18n.T("The zone list could not be read; set the zone later: evo configure --region <zone> (a name such as ru.AZ-2, or a UUID).",
			"Список зон не получен; зону можно задать позже: evo configure --region <зона> (имя, например ru.AZ-2, или UUID)."))
		if err != nil {
			verboseCause(eng.Printer, err)
		}
		return current, nil
	}
	lctx, cancel := context.WithTimeout(ctx, zoneLookupTimeout)
	zones = eng.ZoneChoices(lctx, zones)
	cancel()
	def := 1
	fmt.Fprintln(con.out, i18n.T("Availability zones for new VMs:", "Зоны доступности для новых ВМ:"))
	for i, z := range zones {
		mark := " "
		if z.ID == current {
			mark, def = "*", i+1
		}
		fmt.Fprintf(con.out, " %s%2d) %s  %s\n", mark, i+1, output.SanitizeCell(z.Name), output.SanitizeCell(z.ID))
	}
	prompt := i18n.Tf("Choose a zone (number, name or ID) [%d]: ", "Выберите зону (номер, имя или ID) [%d]: ", def)
	for {
		ans, err := con.ask(ctx, prompt)
		if err != nil {
			return "", fmt.Errorf(i18n.T("read zone: %w", "чтение зоны: %w"), err)
		}
		if ans == "" {
			return zones[def-1].ID, nil
		}
		if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(zones) {
			return zones[n-1].ID, nil
		}
		if z, err := provision.ResolveZone(zones, ans); err == nil {
			return z.ID, nil
		}
		fmt.Fprintln(con.out, i18n.T("Not in the list, try again.", "Такого нет в списке, попробуйте ещё раз."))
	}
}

// askProjectID asks for the project UUID until it gets one; Enter keeps
// the current project.
func askProjectID(ctx context.Context, con *console, current string) (string, error) {
	prompt := i18n.T("Project ID: ", "ID проекта: ")
	if current != "" {
		prompt = i18n.Tf("Project ID [%s]: ", "ID проекта [%s]: ", current)
	}
	for {
		id, err := con.ask(ctx, prompt)
		if err != nil {
			return "", fmt.Errorf(i18n.T("read project ID: %w", "чтение ID проекта: %w"), err)
		}
		if id == "" {
			id = current
		}
		if id == "" {
			return "", clerrors.New(clerrors.CodeConfigInvalid, i18n.T("project ID is required", "нужен ID проекта"),
				i18n.T("Find it in the Cloud.ru console, or pass --project-id", "Он есть в консоли Cloud.ru; можно передать --project-id"))
		}
		if id == current || looksLikeUUID(id) {
			return id, nil
		}
		fmt.Fprintln(con.out, i18n.T("This is not a project UUID. ", "Это не UUID проекта. ")+notProjectUUIDHint())
	}
}

func newConfigureListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: i18n.T("List stored profiles", "Сохранённые профили"),
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := output.New(flagJSON, flagNoColor)
			profiles, err := config.Profiles()
			if err != nil {
				return err
			}
			active, _ := config.ProfileName(flagProfile)
			if printer.IsJSON() {
				return printer.JSON(map[string]any{"profiles": profiles, "active": active, "config_dir": config.Dir()})
			}
			if len(profiles) == 0 {
				printer.Success(i18n.T("No profiles in ", "Нет профилей в ") + config.Dir())
				printer.Hint(i18n.T("Run 'evo configure' to create one.", "Создать профиль: 'evo configure'."))
				return nil
			}
			rows := make([][]string, len(profiles))
			for i, p := range profiles {
				name := p.Name
				if name == active {
					name += " *"
				}
				rows[i] = []string{name, p.ProjectID, p.KeyID, yesNo(p.HasSecret), yesNo(p.HasS3)}
			}
			printer.Table([]string{i18n.T("Profile", "Профиль"), i18n.T("Project ID", "Проект"), "Key ID", i18n.T("Secret", "Секрет"), "S3"}, rows)
			return nil
		},
	}
}

func newConfigureDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <profile>",
		Short: i18n.T("Delete a stored profile and its cached token", "Удалить сохранённый профиль и его токен из кэша"),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := output.New(flagJSON, flagNoColor)
			if dryRunWrite(cmd.Context(), confirm.Preview{Action: "configure delete",
				Summary: i18n.Tf("delete the profile %q and its cached token", "удалить профиль %q и его токен из кэша", args[0]),
				Details: map[string]any{"profile": args[0]}}) {
				return nil
			}
			if err := config.DeleteProfile(args[0]); err != nil {
				return err
			}
			if printer.IsJSON() {
				return printer.JSON(map[string]any{"deleted": args[0]})
			}
			printer.Success(i18n.Tf("Profile %q deleted", "Профиль %q удалён", args[0]))
			return nil
		},
	}
}

func yesNo(b bool) string {
	if b {
		return i18n.T("yes", "да")
	}
	return i18n.T("no", "нет")
}

// keyCheckError adds "checking the access key" to an IAM error. A CLIError
// keeps its code and hint, and the code stays out of the text: the message
// read "проверка ключа доступа: AUTH_FAILED: …" (release audit, R-15).
func keyCheckError(err error) error {
	return clerrors.Prefix(i18n.T("checking the access key: ", "проверка ключа доступа: "), err)
}
