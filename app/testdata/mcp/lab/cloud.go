// Package lab is a world for trying out the meroku MCP server without AWS, Neon,
// a DNS server or a real Terraform: a local server that answers for them, the
// programs built from this repository, and a synthetic project.
package lab

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Cloud answers for S3, STS, DynamoDB, Route 53, SSM, the Neon API and public
// DNS. S3 objects are files below Dir, named <bucket>/<key>, which is where the
// Terraform of the lab keeps its state and its lock too.
type Cloud struct {
	Dir    string
	Server *httptest.Server

	mu       sync.Mutex
	accounts map[string]string // account by access key
	tables   map[string]bool
	zones    []Zone
	public   map[string][]string
	neon     NeonProject
	requests []Request
}

// Zone is a public hosted zone.
type Zone struct {
	ID, Name    string
	NameServers []string
}

// NeonProject is the only project of the Neon account. It has one branch and
// one endpoint, and every database belongs to Owner.
type NeonProject struct {
	ID, Name, Org, Branch, Owner, Password string
	Token                                  string
	PGVersion                              int
	Databases                              []string
}

// Request is one call that the cloud got.
type Request struct {
	Service, Operation, Target string
	AccessKey                  string
	// Changes is set for a call that changes something.
	Changes bool
	// Unknown is set for a call that the cloud has no answer to.
	Unknown bool
}

// NewCloud starts a cloud that keeps its S3 objects in dir. accounts has the
// AWS account of each access key.
func NewCloud(dir string, accounts map[string]string) *Cloud {
	c := &Cloud{Dir: dir, accounts: accounts, tables: map[string]bool{}, public: map[string][]string{}}
	c.Server = httptest.NewServer(c)
	return c
}

// Close stops the server.
func (c *Cloud) Close() { c.Server.Close() }

// AddZone creates a hosted zone.
func (c *Cloud) AddZone(z Zone) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zones = append(c.zones, z)
}

// Delegate makes public DNS answer with these name servers for a domain.
func (c *Cloud) Delegate(domain string, nameServers ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.public[domain] = nameServers
}

// SetNeon replaces the project in Neon.
func (c *Cloud) SetNeon(p NeonProject) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.neon = p
}

// Requests are the calls so far.
func (c *Cloud) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

// Snapshot is everything the cloud holds: S3 objects by <bucket>/<key>, buckets
// with a slash at the end, and tables. Locks of a running Terraform are in it.
func (c *Cloud) Snapshot() (map[string]string, error) {
	out := map[string]string{}
	err := filepath.WalkDir(c.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == c.Dir {
			return err
		}
		name, err := filepath.Rel(c.Dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[filepath.ToSlash(name)+"/"] = ""
			return nil
		}
		data, err := os.ReadFile(path)
		out[filepath.ToSlash(name)] = string(data)
		return err
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.tables {
		out["dynamodb table "+name] = ""
	}
	for _, z := range c.zones {
		out["route53 zone "+z.ID] = z.Name
	}
	return out, err
}

func (c *Cloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	req := Request{Target: r.Method + " " + r.URL.RequestURI()}
	defer func() { c.requests = append(c.requests, req) }()

	if host, ok := strings.CutPrefix(r.URL.Path, InternetPath); ok {
		name, path, _ := strings.Cut(host, "/")
		req.Service = name
		switch name {
		case "console.neon.tech":
			c.serveNeon(w, r, &req, strings.TrimPrefix(path, "api/v2/"))
		case "dns.google":
			c.serveDNS(w, r, &req)
		default:
			req.Unknown = true
			http.Error(w, "no such host in the lab", http.StatusNotImplemented)
		}
		return
	}

	scope := credentialScope.FindStringSubmatch(r.Header.Get("Authorization"))
	if scope == nil {
		req.Unknown = true
		http.Error(w, "the request is not signed", http.StatusForbidden)
		return
	}
	req.AccessKey, req.Service = scope[1], scope[2]
	switch req.Service {
	case "sts":
		c.serveSTS(w, &req, body)
	case "s3":
		c.serveS3(w, r, &req, body)
	case "dynamodb":
		c.serveDynamoDB(w, r, &req, body)
	case "route53":
		c.serveRoute53(w, r, &req)
	case "ssm":
		req.Operation = "GetParametersByPath"
		if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), "."+req.Operation) {
			refuse(w, &req)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"Parameters": []any{}})
	default:
		refuse(w, &req)
	}
}

// InternetPath is where a request to a host on the internet arrives, followed
// by the host and the path.
const InternetPath = "/internet/"

var credentialScope = regexp.MustCompile("Credential=([^/]+)/[0-9]+/[^/]+/([^/]+)/aws4_request")

func refuse(w http.ResponseWriter, req *Request) {
	req.Unknown = true
	http.Error(w, "the lab does not answer "+req.Service+" "+req.Target, http.StatusNotImplemented)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client reports a broken connection
}

func writeXML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header+body)
}

func escaped(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s)) // a buffer takes everything
	return b.String()
}

func (c *Cloud) serveSTS(w http.ResponseWriter, req *Request, body []byte) {
	form, err := url.ParseQuery(string(body))
	req.Operation = form.Get("Action")
	if err != nil || req.Operation != "GetCallerIdentity" {
		refuse(w, req)
		return
	}
	account, ok := c.accounts[req.AccessKey]
	if !ok {
		writeXML(w, http.StatusForbidden, "<ErrorResponse><Error><Type>Sender</Type><Code>InvalidClientTokenId</Code><Message>The security token included in the request is invalid.</Message></Error></ErrorResponse>")
		return
	}
	writeXML(w, http.StatusOK, fmt.Sprintf("<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:iam::%[1]s:user/example</Arn><UserId>EXAMPLE</UserId><Account>%[1]s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>", account))
}

func s3Error(w http.ResponseWriter, status int, code string) {
	writeXML(w, status, "<Error><Code>"+code+"</Code><Message>"+code+"</Message></Error>")
}

func (c *Cloud) serveS3(w http.ResponseWriter, r *http.Request, req *Request, body []byte) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	file := filepath.Join(c.Dir, filepath.FromSlash(bucket), filepath.FromSlash(key))
	_, bucketErr := os.Stat(filepath.Join(c.Dir, filepath.FromSlash(bucket)))
	data, readErr := os.ReadFile(file)
	exists := key != "" && readErr == nil
	etag := func(data []byte) string {
		sum := md5.Sum(data)
		return "\"" + hex.EncodeToString(sum[:]) + "\""
	}

	switch {
	case r.Method == http.MethodGet && bucket == "":
		req.Operation = "ListBuckets"
		entries, err := os.ReadDir(c.Dir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		list := ""
		for _, e := range entries {
			list += "<Bucket><Name>" + escaped(e.Name()) + "</Name></Bucket>"
		}
		writeXML(w, http.StatusOK, "<ListAllMyBucketsResult><Buckets>"+list+"</Buckets></ListAllMyBucketsResult>")
	case r.Method == http.MethodPut && key == "":
		req.Operation, req.Changes = "CreateBucket", true
		if err := os.Mkdir(file, 0o755); errors.Is(err, fs.ErrExist) {
			s3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case bucketErr != nil:
		req.Operation = r.Method + " without a bucket"
		s3Error(w, http.StatusNotFound, "NoSuchBucket")
	case r.Method == http.MethodGet && key != "":
		req.Operation = "GetObject"
		if !exists {
			s3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etag(data))
		_, _ = w.Write(data) // the client reports a broken connection
	case r.Method == http.MethodPut:
		req.Operation, req.Changes = "PutObject", true
		if r.Header.Get("If-None-Match") == "*" && exists {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, body, 0o600)); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", etag(body))
	case r.Method == http.MethodDelete && key != "":
		req.Operation, req.Changes = "DeleteObject", true
		if match := r.Header.Get("If-Match"); match != "" && match != etag(data) {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		refuse(w, req)
	}
}

func (c *Cloud) serveDynamoDB(w http.ResponseWriter, r *http.Request, req *Request, body []byte) {
	_, req.Operation, _ = strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	var in struct{ TableName string }
	if err := json.Unmarshal(body, &in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Target = in.TableName
	table := map[string]any{"TableName": in.TableName, "TableStatus": "ACTIVE"}
	switch req.Operation {
	case "DescribeTable":
		if !c.tables[in.TableName] {
			writeJSON(w, http.StatusBadRequest, map[string]any{"__type": "com.amazonaws.dynamodb.v20120810#ResourceNotFoundException", "message": "Requested resource not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"Table": table})
	case "CreateTable":
		req.Changes = true
		c.tables[in.TableName] = true
		writeJSON(w, http.StatusOK, map[string]any{"TableDescription": table})
	default:
		refuse(w, req)
	}
}

func (c *Cloud) serveRoute53(w http.ResponseWriter, r *http.Request, req *Request) {
	entry := func(z Zone) string {
		return "<HostedZone><Id>/hostedzone/" + escaped(z.ID) + "</Id><Name>" + escaped(z.Name) + ".</Name><CallerReference>lab</CallerReference><Config><PrivateZone>false</PrivateZone></Config></HostedZone>"
	}
	id, one := strings.CutPrefix(r.URL.Path, "/2013-04-01/hostedzone/")
	id, records := strings.CutSuffix(id, "/rrset")
	i := slices.IndexFunc(c.zones, func(z Zone) bool { return z.ID == id })
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/2013-04-01/hostedzonesbyname":
		req.Operation = "ListHostedZonesByName"
		list := ""
		for _, z := range c.zones {
			list += entry(z)
		}
		writeXML(w, http.StatusOK, "<ListHostedZonesByNameResponse><HostedZones>"+list+"</HostedZones><IsTruncated>false</IsTruncated><MaxItems>100</MaxItems></ListHostedZonesByNameResponse>")
	case r.Method == http.MethodGet && one && records && i >= 0:
		req.Operation = "ListResourceRecordSets"
		servers := ""
		for _, ns := range c.zones[i].NameServers {
			servers += "<ResourceRecord><Value>" + escaped(ns) + ".</Value></ResourceRecord>"
		}
		writeXML(w, http.StatusOK, "<ListResourceRecordSetsResponse><ResourceRecordSets><ResourceRecordSet><Name>"+escaped(c.zones[i].Name)+
			".</Name><Type>NS</Type><TTL>300</TTL><ResourceRecords>"+servers+"</ResourceRecords></ResourceRecordSet></ResourceRecordSets><IsTruncated>false</IsTruncated><MaxItems>300</MaxItems></ListResourceRecordSetsResponse>")
	case r.Method == http.MethodGet && one && !records:
		req.Operation = "GetHostedZone"
		if i < 0 {
			writeXML(w, http.StatusNotFound, "<ErrorResponse><Error><Type>Sender</Type><Code>NoSuchHostedZone</Code><Message>No hosted zone found</Message></Error></ErrorResponse>")
			return
		}
		servers := ""
		for _, ns := range c.zones[i].NameServers {
			servers += "<NameServer>" + escaped(ns) + "</NameServer>"
		}
		writeXML(w, http.StatusOK, "<GetHostedZoneResponse>"+entry(c.zones[i])+"<DelegationSet><NameServers>"+servers+"</NameServers></DelegationSet></GetHostedZoneResponse>")
	default:
		refuse(w, req)
	}
}

func (c *Cloud) serveDNS(w http.ResponseWriter, r *http.Request, req *Request) {
	req.Operation = "NS"
	answer := []map[string]any{}
	for _, ns := range c.public[r.URL.Query().Get("name")] {
		answer = append(answer, map[string]any{"name": r.URL.Query().Get("name"), "type": 2, "data": ns + ".", "TTL": 300})
	}
	writeJSON(w, http.StatusOK, map[string]any{"Status": 0, "Answer": answer})
}

func (c *Cloud) serveNeon(w http.ResponseWriter, r *http.Request, req *Request, path string) {
	req.Operation = path
	p := c.neon
	if r.Method != http.MethodGet {
		req.Changes = true
		refuse(w, req)
		return
	}
	if p.Token == "" || r.Header.Get("Authorization") != "Bearer "+p.Token {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "the token is not valid"})
		return
	}
	project := map[string]any{"id": p.ID, "name": p.Name, "org_id": p.Org, "region_id": "aws-us-east-1", "pg_version": p.PGVersion, "default_branch_id": p.Branch}
	databases := []map[string]any{}
	for _, name := range p.Databases {
		databases = append(databases, map[string]any{"name": name, "owner_name": p.Owner, "branch_id": p.Branch})
	}
	branch := "projects/" + p.ID + "/branches/" + p.Branch
	answers := map[string]any{
		"projects":                       map[string]any{"projects": []any{project}},
		"projects/" + p.ID:               map[string]any{"project": project},
		"users/me/organizations":         map[string]any{"organizations": []any{}},
		"projects/" + p.ID + "/branches": map[string]any{"branches": []any{map[string]any{"id": p.Branch, "name": "main", "default": true}}},
		branch + "/endpoints":            map[string]any{"endpoints": []any{map[string]any{"id": "ep-example", "branch_id": p.Branch, "host": "ep-example.neon.invalid", "type": "read_write"}}},
		branch + "/databases":            map[string]any{"databases": databases},
		branch + "/roles":                map[string]any{"roles": []any{map[string]any{"name": p.Owner}}},
		branch + "/roles/" + p.Owner + "/reveal_password": map[string]any{"password": p.Password},
	}
	if p.ID == "" {
		answers = map[string]any{"projects": map[string]any{"projects": []any{}}, "users/me/organizations": answers["users/me/organizations"]}
	}
	answer, ok := answers[path]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, answer)
}
