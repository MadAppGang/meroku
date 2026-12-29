package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/yamledit"
)

// Codes of the errors a typed change ends with, besides those of a deploy.
const (
	codeAmbiguousEntry   = "ambiguous_entry"
	codeFieldRefused     = "field_refused"
	codeFileBusy         = "file_busy"
	codeFileChanged      = "file_changed"
	codeInvalidArguments = "invalid_arguments"
	codeMissingRequired  = "missing_required"
	codeUnknownPath      = "unknown_path"
)

// configChange is a change of one group of an environment's settings.
type configChange struct {
	Env   string
	Group configGroup
	// Set has the shape of the YAML. Objects, maps and entries with a name are
	// merged; every other list replaces the one in the file.
	Set    map[string]interface{}
	Unset  []string
	Rename []renameEntry
	// DryRun computes the answer and writes nothing.
	DryRun bool
	// AllowCommentLoss lets a schema migration that is due drop comments.
	AllowCommentLoss bool
}

// renameEntry gives the list entry at Path another name. What refers to the
// old name stays as it is.
type renameEntry struct {
	Path string `json:"path"`
	To   string `json:"to"`
}

// configChangeResult is the answer to a change. It holds no secret value.
type configChangeResult struct {
	Written        bool            `json:"written"`
	Migrated       bool            `json:"migrated"`
	MigrationNotes []migrationNote `json:"migration_notes"`
	// Backup is the copy made before a migration was written.
	Backup *string `json:"backup"`
	// Digest is that of the file on disk after the call.
	Digest           string            `json:"digest"`
	Changes          []valueChange     `json:"changes"`
	Diff             string            `json:"diff"`
	Warnings         []ConfigWarning   `json:"warnings"`
	LostComments     []commentNote     `json:"lost_comments"`
	CommentsLeft     []commentNote     `json:"comments_left"`
	Replacements     []replacementNote `json:"replacements"`
	ReplacementsNote string            `json:"replacements_note"`
}

// valueChange is one setting before and after. nil means it is not there; a
// null in the file is a pointer to nil.
type valueChange struct {
	Path   string       `json:"path"`
	Before *interface{} `json:"before,omitempty"`
	After  *interface{} `json:"after,omitempty"`
}

// commentNote is a comment that a change concerns. Line counts in the file as
// it was before the change.
type commentNote struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text"`
}

// configChangeAttempts is how often a change is computed again because the file
// was written by somebody else in the meantime.
const configChangeAttempts = 3

// configChangeMu lets the calls of one process follow each other. Between two
// processes, the check of the file's digest finds a change in the meantime.
var configChangeMu sync.Mutex

// applyConfigChange changes the YAML of an environment in the project directory
// root, which must be the working directory. The new text is validated as
// generate does it before anything is written. Every error is a *toolError, and
// after one the file is as it was.
func applyConfigChange(ctx context.Context, root string, c configChange) (configChangeResult, error) {
	secrets, keep := configSecrets(c.Set, configSecretRules)
	mask := newTextMask(secrets, keep...)
	configChangeMu.Lock()
	defer configChangeMu.Unlock()
	var result configChangeResult
	var err error
	for range configChangeAttempts {
		e := &configEdit{root: root, change: c, mask: mask}
		result, err = e.run(ctx)
		var changed *yamledit.ChangedError
		if !errors.As(err, &changed) {
			break
		}
	}
	if err != nil {
		return configChangeResult{}, mask.toolError(asConfigToolError(err))
	}
	return result, nil
}

func asConfigToolError(err error) *toolError {
	var known *toolError
	var ambiguous *yamledit.AmbiguousError
	var unsupported *yamledit.UnsupportedError
	var changed *yamledit.ChangedError
	switch {
	case errors.As(err, &known):
		return known
	case errors.As(err, &ambiguous):
		return &toolError{Code: codeYAMLAmbiguous, Message: "The environment file cannot be read without doubt: " + err.Error(),
			Details: map[string]interface{}{"line": ambiguous.Line}, NextStep: "A person has to correct the file."}
	case errors.As(err, &unsupported):
		return &toolError{Code: codeYAMLUnsupported, Message: "The file cannot be edited without losing its formatting: " + err.Error(),
			Details:  map[string]interface{}{"reason": unsupported.Reason, "line": unsupported.Line},
			NextStep: "A person has to make this change in the file."}
	case errors.As(err, &changed):
		return &toolError{Code: codeFileChanged, Message: "Another program keeps changing the environment file. Nothing was written.",
			NextStep: "Read the settings again and repeat the call."}
	case errors.Is(err, errEnvYAMLBusy):
		return &toolError{Code: codeFileBusy, Message: err.Error(), NextStep: "Repeat the call."}
	}
	return &toolError{Code: codeInternal, Message: err.Error()}
}

func invalidArguments(path, format string, args ...interface{}) *toolError {
	e := &toolError{Code: codeInvalidArguments, Message: fmt.Sprintf(format, args...)}
	if path != "" {
		e.Details = map[string]interface{}{"path": path}
	}
	return e
}

// configEdit is one attempt at a change.
type configEdit struct {
	root   string
	change configChange
	mask   *textMask

	file     envFile
	migrated envMigration
	set      map[string]interface{} // change.Set, checked and with YAML types
}

func (e *configEdit) run(ctx context.Context) (configChangeResult, error) {
	if err := e.read(); err != nil {
		return configChangeResult{}, err
	}
	if err := e.checkArguments(); err != nil {
		return configChangeResult{}, err
	}

	tree, renamed, err := e.propose(e.change.Unset, e.set)
	if err != nil {
		return configChangeResult{}, err
	}
	changes := tree.changes(e.migrated.Want)
	if len(changes) == 0 {
		return emptyConfigChangeResult(e.file.Digest), nil
	}

	result := emptyConfigChangeResult(e.file.Digest)
	result.Changes = changes
	result.Migrated = e.migrated.Change.changed()
	result.MigrationNotes = append(result.MigrationNotes, e.migrated.Notes...)
	if err := e.checkMigrationLoss(); err != nil {
		return configChangeResult{}, err
	}

	proposed, err := renamed.applyMap(tree.data)
	if err != nil {
		return configChangeResult{}, err
	}
	edits, err := yamledit.Diff(renamed.Data, tree.data, envEntryIdentity)
	if err != nil {
		return configChangeResult{}, err
	}
	left, err := yamledit.CommentsLeft(renamed.Data, edits)
	if err != nil {
		return configChangeResult{}, err
	}

	result.Warnings, err = e.validate(proposed.Data)
	if err != nil {
		return configChangeResult{}, err
	}
	result.Replacements = tree.replacementNotes(e.migrated.Want)
	result.ReplacementsNote = replacementsNote(result.Replacements)

	lost, err := e.commentNotes(e.file.Data, e.migrated.Change.Lost)
	if err != nil {
		return configChangeResult{}, err
	}
	lostNow, err := e.commentNotes(renamed.Data, proposed.Lost)
	if err != nil {
		return configChangeResult{}, err
	}
	result.LostComments = append(result.LostComments, append(lost, lostNow...)...)
	leftNow, err := e.commentNotes(renamed.Data, left)
	if err != nil {
		return configChangeResult{}, err
	}
	result.CommentsLeft = append(result.CommentsLeft, leftNow...)
	if result.Diff, err = maskedDiff(e.file.Data, proposed.Data, e.mask); err != nil {
		return configChangeResult{}, err
	}

	if e.change.DryRun {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return configChangeResult{}, err
	}
	final := yamlChange{From: e.file, Data: proposed.Data}
	backup, err := final.write(envWriteOptions{Backup: result.Migrated})
	if err != nil {
		return configChangeResult{}, err
	}
	if backup != "" {
		result.Backup = &backup
	}
	result.Written = true
	result.Digest = yamledit.DigestOf(proposed.Data).String()
	return result, nil
}

func emptyConfigChangeResult(digest yamledit.Digest) configChangeResult {
	return configChangeResult{
		Digest:           digest.String(),
		MigrationNotes:   []migrationNote{},
		Changes:          []valueChange{},
		Warnings:         []ConfigWarning{},
		LostComments:     []commentNote{},
		CommentsLeft:     []commentNote{},
		Replacements:     []replacementNote{},
		ReplacementsNote: replacementsNote(nil),
	}
}

func (e *configEdit) read() error {
	if e.root == "" {
		e.root = "."
	}
	if err := requireWorkingDirectory(e.root); err != nil {
		return err
	}
	if err := validEnvName(e.change.Env); err != nil {
		return &toolError{Code: codeEnvNotFound, Message: err.Error(), NextStep: "Call env_list."}
	}
	var err error
	e.file, err = readProjectEnvFile(e.root, e.change.Env)
	if errors.Is(err, os.ErrNotExist) {
		missing := &toolError{Code: codeEnvNotFound, Message: fmt.Sprintf("There is no environment %q in this project.", e.change.Env), NextStep: "Call env_list."}
		if names, err := listEnvironmentNames(); err == nil {
			slices.Sort(names)
			missing.Details = map[string]interface{}{"environments": names}
		}
		return missing
	}
	if err != nil {
		return err
	}

	data, err := yamledit.Decode(e.file.Data)
	if err != nil {
		return err
	}
	if err := checkSchemaNotNewer(e.file.Path, detectSchemaVersion(data)); err != nil {
		return &toolError{Code: codeSchemaTooNew, Message: err.Error(), NextStep: "A person has to update meroku."}
	}
	// The mask knows the values before anything that can quote one runs.
	e.learnSecrets(data)
	if e.migrated, err = e.file.migrate(io.Discard); err != nil {
		return err
	}
	e.learnSecrets(e.migrated.Want)
	return nil
}

func (e *configEdit) learnSecrets(data map[string]interface{}) {
	secrets, keep := configSecrets(data, configSecretRules)
	e.mask.add(secrets, keep...)
}

func (e *configEdit) checkMigrationLoss() error {
	lost := e.migrated.Change.Lost
	if len(lost) == 0 || e.change.AllowCommentLoss {
		return nil
	}
	notes, err := e.commentNotes(e.file.Data, lost)
	if err != nil {
		return err
	}
	return &toolError{
		Code: codeCommentsWouldBeLost,
		Message: fmt.Sprintf("The file is of an older schema version, and bringing it to the current one drops %d comment(s). Nothing was written.",
			len(lost)),
		Details:  map[string]interface{}{"comments": notes},
		NextStep: "Send the call again with allow_comment_loss: true. The backup keeps the comments.",
	}
}

// commentNotes describes comments of text without what they may hide.
func (e *configEdit) commentNotes(text []byte, comments []yamledit.LostComment) ([]commentNote, error) {
	if len(comments) == 0 {
		return nil, nil
	}
	data, err := yamledit.Decode(text)
	if err != nil {
		return nil, err
	}
	masked, err := maskEnvText(text, e.mask)
	if err != nil {
		return nil, err
	}
	lines := originalLines(splitLines(e.file.Data), splitLines(text))
	notes := make([]commentNote, 0, len(comments))
	for _, c := range comments {
		note := commentNote{Path: pathOfSteps(data, c.Owner), Text: masked.comment(c.Line, c.Text)}
		if c.Line >= 1 && c.Line <= len(lines) {
			note.Line = lines[c.Line-1]
		}
		notes = append(notes, note)
	}
	return notes, nil
}

// propose makes the wanted data from the migrated file: renames, then unsets,
// then sets. renamed is the file with only the names changed, in place, so that
// an entry keeps its text and comments under its new name.
func (e *configEdit) propose(unset []string, set map[string]interface{}) (tree *configTree, renamed envFile, err error) {
	renamed = e.migrated.Change.file()
	if tree, err = newConfigTree(e.migrated.Want, renamed.Data); err != nil {
		return nil, renamed, err
	}
	for _, r := range e.change.Rename {
		edits, err := tree.rename(r)
		if err != nil {
			return nil, renamed, err
		}
		change, err := renamed.applyEdits(edits)
		if err != nil {
			return nil, renamed, err
		}
		renamed = change.file()
	}
	removed := map[string]bool{}
	for _, path := range unset {
		canonical, err := tree.unset(path)
		if err != nil {
			return nil, renamed, err
		}
		removed[canonical] = true
	}
	if len(set) > 0 {
		if err := tree.set(configRoot, yamlMapping{stringKeyed: tree.data}, set, removed); err != nil {
			return nil, renamed, err
		}
	}
	return tree, renamed, nil
}

// validate runs the checks and the render of generate on a proposed text and
// returns the warnings about it.
func (e *configEdit) validate(text []byte) ([]ConfigWarning, error) {
	checked := e.checkText(text)
	if checked.refusal != nil {
		return nil, e.validationError(checked.refusal, "")
	}

	hasTemplate := true
	if _, err := os.Stat(envTemplateFile(e.root)); errors.Is(err, os.ErrNotExist) {
		hasTemplate = false
	}
	switch {
	case hasTemplate:
		if err := e.render(checked.envMap); err != nil {
			return nil, e.renderError(err)
		}
	case len(e.change.Unset) > 0:
		return nil, &toolError{
			Code:     codeInfrastructureMissing,
			Message:  "The project has no infrastructure/ directory, so nothing can tell whether the generated Terraform needs a removed setting. Nothing was written.",
			NextStep: "A person can fetch it with: " + updateInfrastructureCommand,
		}
	}

	warnings := checked.warnings
	if !hasTemplate {
		warnings = append(warnings, ConfigWarning{
			Code: warnCodeRenderNotChecked, Item: envItem(),
			Title:  "The generated Terraform was not checked",
			Detail: "The project has no infrastructure/ directory, so the settings were validated but not rendered.",
		})
	}
	extra, err := e.changeWarnings(text)
	if err != nil {
		return nil, err
	}
	warnings = normalizeConfigWarnings(append(warnings, extra...))
	for i := range warnings {
		if warnings[i].Code == warnCodeUnknownKey {
			continue
		}
		warnings[i].Title = e.mask.text(warnings[i].Title)
		warnings[i].Detail = e.mask.text(warnings[i].Detail)
	}
	return warnings, nil
}

// checkedConfig is what the validators say about a text.
type checkedConfig struct {
	// envMap is the map the template renders from.
	envMap   map[string]interface{}
	warnings []ConfigWarning
	refusal  error
}

func (e *configEdit) checkText(text []byte) checkedConfig {
	envMap, err := loadEnvMapFromBytes(text, e.file.Path)
	if err != nil {
		return checkedConfig{refusal: err}
	}
	checked := e.checkMap(envMap)
	if checked.refusal == nil {
		// The parts of meroku that read the YAML into the structs would fail
		// on a value of the wrong type.
		var env Env
		checked.refusal = yaml.Unmarshal(text, &env)
	}
	return checked
}

func (e *configEdit) checkMap(envMap map[string]interface{}) (checked checkedConfig) {
	defer func() {
		if r := recover(); r != nil {
			checked.refusal = fmt.Errorf("the settings could not be validated: %v", r)
		}
	}()
	applySessionIdentityMap(e.change.Env, envMap)
	checked.envMap = envMap
	checked.warnings, checked.refusal = checkEnvMap(envMap, warningInputs{
		EnvName:      e.change.Env,
		EnvFile:      e.file.Path,
		Siblings:     siblingVPCCIDRUses,
		XRaySiblings: siblingXRayIndexingUses,
	})
	return checked
}

func (e *configEdit) render(envMap map[string]interface{}) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the template failed: %v", r)
		}
	}()
	_, err = renderEnv(e.root, e.change.Env, envMap, renderOverrides{})
	return err
}

// refusalOf is what generate says against a text, or nil.
func (e *configEdit) refusalOf(text []byte) error {
	checked := e.checkText(text)
	if checked.refusal != nil {
		return checked.refusal
	}
	return e.render(checked.envMap)
}

// validationError is a refusal in the words of the validator, after an
// introduction if there is one.
func (e *configEdit) validationError(refusal error, introduction string) *toolError {
	message := introduction + refusal.Error()
	next := "Correct the change and call again. Nothing was written."
	if before := e.refusalOf(e.migrated.Change.Data); before != nil && before.Error() == refusal.Error() {
		message += "\nThe file had the same error before this change."
		next = "Send one change that also corrects this error. Nothing was written."
	}
	return &toolError{Code: codeValidationFailed, Message: message, NextStep: next}
}

// renderError explains a render that failed. When the file renders without the
// change, a removed setting that the template needs is named.
func (e *configEdit) renderError(failure error) *toolError {
	if len(e.change.Unset) == 0 || e.refusalOf(e.migrated.Change.Data) != nil {
		return e.validationError(failure, "")
	}
	var needed []string
	for _, path := range e.change.Unset {
		tree, renamed, err := e.propose([]string{path}, nil)
		if err != nil {
			continue
		}
		alone, err := renamed.applyMap(tree.data)
		if err != nil {
			continue
		}
		if checked := e.checkText(alone.Data); checked.refusal == nil && e.render(checked.envMap) != nil {
			needed = append(needed, "`"+path+"`")
		}
	}
	if len(needed) == 0 {
		return e.validationError(failure, "")
	}
	return e.validationError(failure, strings.Join(needed, ", ")+" cannot be removed: the generated Terraform needs a value.\n")
}

// changeWarnings are the warnings that generate does not have.
func (e *configEdit) changeWarnings(text []byte) ([]ConfigWarning, error) {
	data, err := yamledit.Decode(text)
	if err != nil {
		return nil, err
	}
	var out []ConfigWarning
	for _, path := range unknownConfigKeys(data) {
		out = append(out, ConfigWarning{
			Code: warnCodeUnknownKey, Item: envItem(),
			Title:  "meroku does not know the key " + path,
			Detail: "The key " + path + " has no effect. It was kept.",
		})
	}
	if scalarText(data["aws_profile"]) != scalarText(e.migrated.Want["aws_profile"]) {
		out = append(out, ConfigWarning{
			Code: warnCodeProfileNotChecked, Item: envItem(),
			Title:  "The AWS profile was not checked",
			Detail: "Whether the profile can log in, and whether it belongs to the environment's account, shows when a plan is made.",
		})
	}
	disabled, err := e.disabledItemWarnings(text)
	return append(out, disabled...), err
}

// disabledItemLists are the lists whose disabled entries generate leaves out
// before it validates the rest.
var disabledItemLists = []struct {
	block, key string
	kind       string
	what       string
}{
	{"", "services", WarningKindService, "service"},
	{"", "scheduled_tasks", WarningKindScheduledTask, "scheduled task"},
	{"", "event_processor_tasks", WarningKindEventTask, "event task"},
	{"compute", "pools", WarningKindComputePool, "compute pool"},
}

// disabledItemWarnings validates the settings once for each disabled entry as
// if it were enabled.
func (e *configEdit) disabledItemWarnings(text []byte) ([]ConfigWarning, error) {
	var out []ConfigWarning
	for _, l := range disabledItemLists {
		for i := 0; ; i++ {
			envMap, err := loadEnvMapFromBytes(text, e.file.Path)
			if err != nil {
				return nil, err
			}
			holder := yamlMapping{stringKeyed: envMap}
			if l.block != "" {
				holder, _ = holder.mapping(l.block)
			}
			list := holder.list(l.key)
			if i >= len(list) {
				break
			}
			entry, ok := asYAMLMapping(list[i])
			if !ok || scalarText(entry.valueOf("enabled")) != "false" {
				continue
			}
			entry.put("enabled", true)
			name := scalarText(entry.valueOf("name"))
			if refusal := e.checkMap(envMap).refusal; refusal != nil {
				out = append(out, ConfigWarning{
					Code: warnCodeDisabledItemInvalid, Item: workloadItem(l.kind, name),
					Title:  fmt.Sprintf("The disabled %s %s has an error", l.what, name),
					Detail: "It is off, so nothing fails now. Turned on, meroku generate would refuse it: " + refusal.Error(),
				})
			}
		}
	}
	return out, nil
}

func splitLines(text []byte) []string {
	text = bytes.TrimSuffix(text, []byte("\n"))
	lines := strings.Split(string(text), "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}
