package main

// plan_uploads.go finds the local files that the apply of a plan uploads.
//
// Terraform reads such a file twice: the plan can take a hash of it, and the
// apply sends what is there then. So the file must be there when the plan is
// made, unless the apply builds it, and must be the one the plan has seen.

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// uploadKind says how a resource type names a file that its apply uploads.
type uploadKind struct {
	// path is the attribute with the path.
	path string
	// hashes are the attributes that can have a hash of the content, and the
	// lengths in bytes of the hashes that they have.
	hashes map[string][]int
}

var (
	anyHash     = []int{md5.Size, sha1.Size, sha256.Size, sha512.Size}
	lambdaHash  = map[string][]int{"source_code_hash": {sha256.Size}}
	s3Hashes    = map[string][]int{"etag": {md5.Size}, "source_hash": anyHash}
	uploadKinds = map[string]uploadKind{
		"aws_lambda_function":      {path: "filename", hashes: lambdaHash},
		"aws_lambda_layer_version": {path: "filename", hashes: lambdaHash},
		"aws_s3_bucket_object":     {path: "source", hashes: s3Hashes},
		"aws_s3_object":            {path: "source", hashes: s3Hashes},
		"aws_synthetics_canary":    {path: "zip_file"},
	}
)

// planUpload is a file that the apply of a plan uploads.
type planUpload struct {
	Address   string
	Attribute string
	// Path is absolute, or seen from the working directory of this process. It
	// is empty when only the apply knows it.
	Path string
	// Sensitive: the plan marks the path so, and nothing may show it.
	Sensitive bool
	// Sent: the apply sends the content for certain. An update of other
	// settings does not always read the file.
	Sent bool
	// Built: something in the plan can build the file before it is sent.
	Built bool
	// Named: something in the plan writes a file with this very path.
	Named bool
	// Archived: a data source has written the file while the plan was made.
	Archived bool
	// Hash is the hash of the content that the plan has, or nil.
	Hash []byte
}

// name says which file it is, without a path that is sensitive.
func (u planUpload) name() string {
	return fmt.Sprintf("the file of %s %s, whose path is sensitive", u.Address, u.Attribute)
}

// plannedUploadChange is one resource of terraform show -json.
type plannedUploadChange struct {
	Address string `json:"address"`
	Module  string `json:"module_address"`
	Mode    string `json:"mode"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Change  struct {
		Actions         []string               `json:"actions"`
		Before          map[string]interface{} `json:"before"`
		After           map[string]interface{} `json:"after"`
		AfterUnknown    map[string]interface{} `json:"after_unknown"`
		BeforeSensitive interface{}            `json:"before_sensitive"`
		AfterSensitive  interface{}            `json:"after_sensitive"`
	} `json:"change"`
}

// archivesOf adds the archives that data sources of m have written, by path.
// The value is the hash of the content, or nil.
func (m plannedModule) archivesOf(dir string, out map[string][]byte) {
	for _, r := range m.Resources {
		path, _ := r.Values["output_path"].(string)
		if r.Mode != "data" || r.Type != "archive_file" || path == "" {
			continue
		}
		sum, _ := r.Values["output_base64sha256"].(string)
		out[realPath(uploadPath(dir, path))] = contentHash(sum, []int{sha256.Size})
	}
	for _, child := range m.ChildModules {
		child.archivesOf(dir, out)
	}
}

type plannedModule struct {
	Resources []struct {
		Mode   string                 `json:"mode"`
		Type   string                 `json:"type"`
		Values map[string]interface{} `json:"values"`
	} `json:"resources"`
	ChildModules []plannedModule `json:"child_modules"`
}

// uploadPath is path as the AWS provider finds it when Terraform runs in dir.
func uploadPath(dir, path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

// realPath is path without links, or path itself when that cannot be found out.
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

type configuredModule struct {
	Resources []struct {
		Mode         string            `json:"mode"`
		Type         string            `json:"type"`
		Name         string            `json:"name"`
		Provisioners []json.RawMessage `json:"provisioners"`
	} `json:"resources"`
	ModuleCalls map[string]struct {
		Module configuredModule `json:"module"`
	} `json:"module_calls"`
}

// provisioned adds the addresses of the resources with provisioners, without
// the keys of instances.
func (m configuredModule) provisioned(module string, out map[string]bool) {
	for _, r := range m.Resources {
		if len(r.Provisioners) > 0 {
			out[module+r.Type+"."+r.Name] = true
		}
	}
	for name, call := range m.ModuleCalls {
		call.Module.provisioned(module+"module."+name+".", out)
	}
}

var reInstanceKey = regexp.MustCompile(`\[(?:"(?:[^"\\]|\\.)*"|\d+)\]`)

// uploadsOfPlan are the files that the apply of a plan uploads. data is the
// output of terraform show -json, and dir the directory Terraform runs in.
func uploadsOfPlan(dir string, data []byte) ([]planUpload, error) {
	var doc struct {
		ResourceChanges []plannedUploadChange `json:"resource_changes"`
		Configuration   struct {
			RootModule configuredModule `json:"root_module"`
		} `json:"configuration"`
		PlannedValues struct {
			RootModule plannedModule `json:"root_module"`
		} `json:"planned_values"`
		PriorState struct {
			Values struct {
				RootModule plannedModule `json:"root_module"`
			} `json:"values"`
		} `json:"prior_state"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("Terraform's description of the plan is not valid JSON")
	}
	provisioned := map[string]bool{}
	doc.Configuration.RootModule.provisioned("", provisioned)
	archives := map[string][]byte{}
	doc.PriorState.Values.RootModule.archivesOf(dir, archives)
	doc.PlannedValues.RootModule.archivesOf(dir, archives)

	var out []planUpload
	for _, rc := range doc.ResourceChanges {
		u, ok := uploadOf(rc)
		if !ok {
			continue
		}
		if u.Path == "" {
			out = append(out, u)
			continue
		}
		u.Path = uploadPath(dir, u.Path)
		real := realPath(u.Path)
		if sum, ok := archives[real]; ok {
			u.Archived, u.Hash = true, sum
		}
		for _, other := range doc.ResourceChanges {
			if _, uploads := uploadKinds[other.Type]; !uploads {
				u.Named = u.Named || other.names(dir, real)
				u.Built = u.Built || u.Named || other.canBuild(provisioned)
			}
		}
		out = append(out, u)
	}
	return out, nil
}

func uploadOf(rc plannedUploadChange) (planUpload, bool) {
	kind, uploads := uploadKinds[rc.Type]
	path, _ := rc.Change.After[kind.path].(string)
	if !uploads || path == "" && rc.Change.AfterUnknown[kind.path] != true {
		return planUpload{}, false
	}
	u := planUpload{Address: rc.Address, Attribute: kind.path, Path: path}
	switch classifyActions(rc.Change.Actions) {
	case planCreate, planReplace:
		u.Sent = true
	case planUpdate:
		u.Sent = rc.changes(kind.path)
	default:
		return planUpload{}, false
	}
	for _, mask := range []interface{}{rc.Change.BeforeSensitive, rc.Change.AfterSensitive} {
		if fields, ok := mask.(map[string]interface{}); mask == true || ok && fields[kind.path] == true {
			u.Sensitive = true
		}
	}
	for name, sizes := range kind.hashes {
		// An update that leaves the hash alone keeps the one of an earlier file.
		if classifyActions(rc.Change.Actions) == planUpdate && !rc.changes(name) {
			continue
		}
		u.Sent = true
		if text, _ := rc.Change.After[name].(string); u.Hash == nil {
			u.Hash = contentHash(text, sizes)
		}
	}
	return u, true
}

func (rc plannedUploadChange) changes(attribute string) bool {
	return rc.Change.AfterUnknown[attribute] == true || !reflect.DeepEqual(rc.Change.Before[attribute], rc.Change.After[attribute])
}

// builtPathAttributes are the attributes in which resources and data sources
// name the file that they write.
var builtPathAttributes = []string{"filename", "output_path", "output_file", "path", "destination"}

// pending reports a change that the apply makes, or a data source that it reads.
func (rc plannedUploadChange) pending() bool {
	switch classifyActions(rc.Change.Actions) {
	case planCreate, planReplace, planUpdate:
		return true
	}
	return rc.Mode == "data" && len(rc.Change.Actions) == 1 && rc.Change.Actions[0] == "read"
}

// canBuild reports a pending change that can write any file: it runs commands,
// or does not know yet which file it writes.
func (rc plannedUploadChange) canBuild(provisioned map[string]bool) bool {
	if !rc.pending() {
		return false
	}
	switch classifyActions(rc.Change.Actions) {
	case planCreate, planReplace:
		if provisioned[reInstanceKey.ReplaceAllString(rc.Address, "")] {
			return true
		}
	}
	if rc.Mode == "data" && rc.Type == "external" {
		return true
	}
	for _, name := range builtPathAttributes {
		if rc.Change.AfterUnknown[name] == true {
			return true
		}
	}
	return false
}

// names reports a pending change with the path of a file, which is given
// without links.
func (rc plannedUploadChange) names(dir, path string) bool {
	if !rc.pending() {
		return false
	}
	for _, v := range rc.Change.After {
		if text, ok := v.(string); ok && text != "" && realPath(uploadPath(dir, text)) == path {
			return true
		}
	}
	return false
}

// contentHash is the hash that text writes in hex or base64, or nil when it is
// no hash of one of the sizes. A module can put something else there, such as
// a checksum of its sources.
func contentHash(text string, sizes []int) []byte {
	text = strings.Trim(text, `"`)
	for _, decode := range []func(string) ([]byte, error){hex.DecodeString, base64.StdEncoding.DecodeString} {
		sum, err := decode(text)
		if err != nil {
			continue
		}
		for _, size := range sizes {
			if len(sum) == size {
				return sum
			}
		}
	}
	return nil
}

// fileDigests are the hashes of one reading of a file, by their length.
type fileDigests map[int][]byte

func digestsOfFile(path string) (fileDigests, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h5, h1, h256, h512 := md5.New(), sha1.New(), sha256.New(), sha512.New()
	if _, err := io.Copy(io.MultiWriter(h5, h1, h256, h512), f); err != nil {
		return nil, err
	}
	return fileDigests{md5.Size: h5.Sum(nil), sha1.Size: h1.Sum(nil), sha256.Size: h256.Sum(nil), sha512.Size: h512.Sum(nil)}, nil
}

// sumAt is the checksum of the file key, in whichever group it is.
func (in planInputs) sumAt(key string) string {
	for _, s := range []fileSums{in.Archives, in.Infrastructure, in.Custom, in.Generated, in.LockFile, in.YAML} {
		if s[key] != "" {
			return s[key]
		}
	}
	return ""
}

// addUpload reads the file at path, unless a group has it already, and records
// it as key. The digests are nil when there is no regular file.
func (in *planInputs) addUpload(key, path string) (fileDigests, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	digests, err := digestsOfFile(path)
	if err != nil {
		return nil, err
	}
	if in.sumAt(key) == "" {
		in.Archives[key] = hex.EncodeToString(digests[sha256.Size])
	}
	return digests, nil
}

// addUploads adds the files that the plan uploads. before is what was there when
// Terraform started to plan, at since. replaced are the files that somebody
// changed after that: the plan has no hash of them, or the one of another
// content. A file that something in the plan names as its own is not replaced.
//
// A hash that never was the one of the content looks the same, because a module
// may use the attribute for a checksum of its own. So a file that did not
// change while the plan was made is not refused.
func (in *planInputs) addUploads(root string, uploads []planUpload, before planInputs, since time.Time) (replaced []string, err error) {
	for _, u := range uploads {
		key := projectPath(root, u.Path)
		shown := key
		if u.Sensitive {
			shown = u.name()
			if in.Hidden == nil {
				in.Hidden = map[string]string{}
			}
			in.Hidden[key] = shown
		}
		digests, err := in.addUpload(key, u.Path)
		if err != nil {
			return nil, fmt.Errorf("reading what the plan uploads: %w", withoutPath(err, in.Hidden[key]))
		}
		if digests == nil {
			if _, err := os.Stat(u.Path); errors.Is(err, fs.ErrNotExist) && u.Sent && !u.Built {
				return nil, missingUploadError(u, shown)
			}
			continue
		}
		if u.Hash == nil && (u.Named || u.Archived) || u.Hash != nil && string(digests[len(u.Hash)]) == string(u.Hash) {
			continue
		}
		if was := before.sumAt(key); was != "" {
			if was == hex.EncodeToString(digests[sha256.Size]) {
				continue
			}
		} else if info, err := os.Stat(u.Path); err == nil && !writtenSince(info.ModTime(), since) {
			continue
		}
		replaced = append(replaced, shown)
	}
	return replaced, nil
}

// writtenSince reports a file with the time modified that was written at since
// or later. A file system that keeps whole seconds rounds the time down.
func writtenSince(modified, since time.Time) bool {
	if modified.Nanosecond() == 0 {
		since = since.Truncate(time.Second)
	}
	return !modified.Before(since)
}

func missingUploadError(u planUpload, shown string) *toolError {
	e := &toolError{Code: codeValidationFailed,
		Message:  fmt.Sprintf("%s of %s names a file that does not exist, and nothing in the plan builds it: %s", u.Attribute, u.Address, shown),
		Details:  map[string]interface{}{"address": u.Address, "field": u.Attribute},
		NextStep: "Build the file or correct the path, then call plan again."}
	if u.Sensitive {
		e.Message = fmt.Sprintf("%s of %s names a file that does not exist, and nothing in the plan builds it. Its path is sensitive.", u.Attribute, u.Address)
	} else {
		e.Details["file"] = shown
	}
	return e
}

// withoutPath is err without the path of a file whose path may not be shown.
// hidden is the name for it, or empty.
func withoutPath(err error, hidden string) error {
	var path *fs.PathError
	if hidden != "" && errors.As(err, &path) {
		return fmt.Errorf("%s: %w", hidden, path.Err)
	}
	return err
}
