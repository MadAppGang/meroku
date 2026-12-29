package lab

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

// Names and values of the synthetic project.
const (
	Account   = "000000000000"
	Profile   = "example-dev"
	AccessKey = "EXAMPLEKEYOFTHEPROFILE"
	Region    = "eu-central-1"

	// What Terraform and Neon make up. The passwords must never be shown.
	ZoneID           = "ZEXAMPLEZONE"
	NeonID           = "project-example"
	NeonBranch       = "branch-example"
	SecretKey        = "planted-aws-secret-key"
	DatabasePassword = "planted-database-password"
	RolePassword     = "planted-role-password"
)

// Programs are the programs of a lab, built from the working tree.
type Programs struct {
	// Meroku is meroku as it is released.
	Meroku string
	// MerokuOnline is the same meroku, except that its requests to the Neon API
	// and to public DNS go to the cloud of the lab (see internet.go.txt).
	MerokuOnline string
	// Dir has the terraform of the lab, for PATH.
	Dir string
	// FakeTerraform is testdata/faketerraform.
	FakeTerraform string
}

// Build builds the programs into dir. appDir is the source directory of meroku.
func Build(dir, appDir string, race bool) (Programs, error) {
	appDir, err := filepath.Abs(appDir)
	if err != nil {
		return Programs{}, err
	}
	version, err := pinnedTerraform(appDir)
	if err != nil {
		return Programs{}, err
	}
	overlay := filepath.Join(dir, "overlay.json")
	files, err := json.Marshal(map[string]any{"Replace": map[string]string{
		filepath.Join(appDir, "lab_internet.go"): filepath.Join(appDir, "testdata", "mcp", "lab", "internet.go.txt"),
	}})
	if err != nil {
		return Programs{}, err
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, "bin"), 0o755), os.WriteFile(overlay, files, 0o600)); err != nil {
		return Programs{}, err
	}

	p := Programs{
		Meroku: filepath.Join(dir, "meroku"), MerokuOnline: filepath.Join(dir, "meroku-online"),
		Dir: filepath.Join(dir, "bin"), FakeTerraform: filepath.Join(dir, "faketerraform"),
	}
	flags := []string{}
	if race {
		flags = append(flags, "-race")
	}
	setVersion := "-X main.defaultVersion=" + version
	builds := [][]string{
		append(flags[:len(flags):len(flags)], "-o", p.Meroku, "."),
		append(flags[:len(flags):len(flags)], "-overlay", overlay, "-o", p.MerokuOnline, "."),
		{"-ldflags", setVersion, "-o", p.FakeTerraform, "./testdata/faketerraform"},
		{"-ldflags", setVersion, "-o", filepath.Join(p.Dir, "terraform"), "./testdata/mcp/terraform"},
	}
	failed := make([]error, len(builds))
	var all sync.WaitGroup
	for i, args := range builds {
		all.Go(func() {
			build := exec.Command("go", append([]string{"build"}, args...)...)
			build.Dir = appDir
			if out, err := build.CombinedOutput(); err != nil {
				failed[i] = fmt.Errorf("go build %s: %w\n%s", strings.Join(args, " "), err, out)
			}
		})
	}
	all.Wait()
	return p, errors.Join(failed...)
}

var rePinned = regexp.MustCompile("pinnedTerraformVersion\\s*=\\s*\"([0-9.]+)\"")

// pinnedTerraform is the version that a new environment gets.
func pinnedTerraform(appDir string) (string, error) {
	source, err := os.ReadFile(filepath.Join(appDir, "terraform_version.go"))
	if err != nil {
		return "", err
	}
	m := rePinned.FindSubmatch(source)
	if m == nil {
		return "", errors.New("terraform_version.go does not name the pinned version")
	}
	return string(m[1]), nil
}

// Project is a synthetic project and the world its meroku runs in.
type Project struct {
	Root  string
	Cloud *Cloud
	// Env is the whole environment for meroku. It has nothing of this
	// machine's AWS or Neon settings, and its proxy refuses every connection.
	Env []string

	// AWSConfig and AWSCredentials are its AWS files.
	AWSConfig, AWSCredentials string

	control string
}

// NewProject creates a project without environments below dir, with the modules
// and the template of the working tree, and a cloud for it.
func NewProject(dir, appDir string, programs Programs) (*Project, error) {
	p := &Project{Root: filepath.Join(dir, "project"), control: filepath.Join(dir, "terraform")}
	home, s3 := filepath.Join(dir, "home"), filepath.Join(dir, "s3")
	for _, d := range []string{p.Root, p.control, home, s3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := copyInfrastructure(filepath.Dir(appDir), filepath.Join(p.Root, "infrastructure")); err != nil {
		return nil, err
	}
	p.AWSConfig, p.AWSCredentials = filepath.Join(home, "aws-config"), filepath.Join(home, "aws-credentials")
	if err := errors.Join(
		os.WriteFile(p.AWSConfig, []byte("[profile "+Profile+"]\nregion = "+Region+"\n"), 0o600),
		os.WriteFile(p.AWSCredentials, []byte("["+Profile+"]\naws_access_key_id = "+AccessKey+"\naws_secret_access_key = "+SecretKey+"\n"), 0o600),
		p.SetTerraform(Terraform{}),
	); err != nil {
		return nil, err
	}
	p.Cloud = NewCloud(s3, map[string]string{AccessKey: Account})
	const nowhere = "http://127.0.0.1:1"
	p.Env = []string{
		"PATH=" + strings.Join([]string{programs.Dir, "/usr/bin", "/bin", "/usr/sbin", "/sbin"}, string(os.PathListSeparator)),
		"HOME=" + home, "TMPDIR=" + os.TempDir(), "XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"AWS_CONFIG_FILE=" + p.AWSConfig, "AWS_SHARED_CREDENTIALS_FILE=" + p.AWSCredentials,
		"AWS_ENDPOINT_URL=" + p.Cloud.Server.URL, "AWS_EC2_METADATA_DISABLED=true",
		// Keys in the shell belong to nobody the cloud knows.
		"AWS_ACCESS_KEY_ID=EXAMPLEKEYOFTHESHELL", "AWS_SECRET_ACCESS_KEY=example",
		"HTTP_PROXY=" + nowhere, "HTTPS_PROXY=" + nowhere, "NO_PROXY=127.0.0.1",
		"LAB_INTERNET=" + p.Cloud.Server.URL + InternetPath,
		"LAB_TERRAFORM=" + p.control, "LAB_S3=" + s3, "LAB_FAKE_TERRAFORM=" + programs.FakeTerraform,
	}
	return p, nil
}

// Terraform is what the lab's Terraform does beside planning the project's
// main.tf. The fields are those of testdata/faketerraform.
type Terraform struct {
	// Resources replaces the resources that main.tf stands for.
	Resources []Resource       `json:"resources,omitempty"`
	Rules     []map[string]any `json:"rules,omitempty"`
}

// Resource is one resource of the configuration.
type Resource struct {
	Address        string         `json:"address"`
	Provider       string         `json:"provider,omitempty"`
	Values         map[string]any `json:"values"`
	Sensitive      []string       `json:"sensitive,omitempty"`
	Unknown        []string       `json:"unknown,omitempty"`
	ForceNew       []string       `json:"force_new,omitempty"`
	ImportID       string         `json:"import_id,omitempty"`
	PreventDestroy bool           `json:"prevent_destroy,omitempty"`
}

// SetTerraform replaces what Terraform does from its next start on.
func (p *Project) SetTerraform(t Terraform) error {
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	file := p.ControlFile("base.json")
	if err := os.WriteFile(file+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(file+".new", file)
}

// ControlFile is a file that a rule names in wait_for or started_file.
func (p *Project) ControlFile(name string) string { return filepath.Join(p.control, name) }

// TerraformCall is one run of the lab's Terraform.
type TerraformCall struct {
	Args   []string          `json:"args"`
	Dir    string            `json:"dir"`
	Env    []string          `json:"env"`
	Values map[string]string `json:"values"`
}

// TerraformCalls are the runs so far.
func (p *Project) TerraformCalls() ([]TerraformCall, error) {
	data, err := os.ReadFile(p.ControlFile("calls.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []TerraformCall
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var c TerraformCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// copyInfrastructure makes the infrastructure/ directory that meroku update
// would install, from the repository at repo.
func copyInfrastructure(repo, into string) error {
	skip := map[string]bool{".terraform": true, ".build": true, "node_modules": true, ".yarn": true}
	for _, part := range []string{"env", "modules", "version.txt"} {
		err := filepath.WalkDir(filepath.Join(repo, part), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name, err := filepath.Rel(repo, path)
			if err != nil {
				return err
			}
			target := filepath.Join(into, name)
			switch {
			case d.IsDir() && skip[d.Name()]:
				return filepath.SkipDir
			case d.IsDir():
				return os.MkdirAll(target, 0o755)
			case !d.Type().IsRegular() || strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".terraform.lock.hcl"):
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o644)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Supported reports whether the lab runs on this system. Its Terraform replaces
// its own process, and meroku deploys over MCP, only where that is possible.
func Supported() bool { return runtime.GOOS != "windows" }
