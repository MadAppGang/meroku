package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/servicediscovery"
	sdtypes "github.com/aws/aws-sdk-go-v2/service/servicediscovery/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/yamledit"
)

type Environment struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsActive  bool   `json:"isActive"`
	Profile   string `json:"profile,omitempty"`
	AccountID string `json:"accountId,omitempty"`
}

type ConfigResponse struct {
	Content string `json:"content"`
	// Digest identifies Content. A save that sends it back is refused when the
	// file has changed since.
	Digest string `json:"digest"`
}

type ErrorResponse struct {
	Error string `json:"error"`
	// Code names an error the client tells apart from others.
	Code string `json:"code,omitempty"`
}

// requestError is a failed request with the HTTP status that answers it.
type requestError struct {
	status int
	code   string
	msg    string
}

func (e *requestError) Error() string { return e.msg }

// writeEnvFileError answers a request that could not read or change an env
// YAML.
func writeEnvFileError(w http.ResponseWriter, err error) {
	var (
		request     *requestError
		changed     *yamledit.ChangedError
		ambiguous   *yamledit.AmbiguousError
		unsupported *yamledit.UnsupportedError
	)
	switch {
	case errors.As(err, &request):
		writeJSON(w, request.status, ErrorResponse{Error: request.msg, Code: request.code})
	case errors.As(err, &changed):
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error() + ". Nothing was saved. Load it again and repeat the change", Code: "config_changed"})
	case errors.As(err, &unsupported):
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{Error: err.Error(), Code: "yaml_unsupported"})
	case errors.As(err, &ambiguous):
		writeAPIError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(w, http.StatusNotFound, "environment not found")
	case errors.Is(err, errEnvYAMLBusy):
		writeAPIError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeAPIError(w, http.StatusInternalServerError, err.Error())
	}
}

func getEnvironments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var environments []Environment

	names, paths, err := projectEnvFiles(".")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: err.Error()})
		return
	}

	for _, name := range names {
		env := Environment{
			Name: name,
			Path: paths[name],
		}

		// Check if this is the active environment
		if name == selectedEnvironment {
			env.IsActive = true
			env.Profile = selectedAWSProfile

			// Load the environment to get account ID
			if envData, err := loadWebEnv(name); err == nil {
				env.AccountID = envData.AccountID
			}
		}

		environments = append(environments, env)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(environments)
}

func getEnvironmentConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	envName, ok := envNameParameter(w, r)
	if !ok {
		return
	}
	f, err := readProjectEnvFile("", envName)
	if err != nil {
		writeEnvFileError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ConfigResponse{Content: string(f.Data), Digest: f.Digest.String()})
}

// envNameParameter returns the name parameter, or answers the request when it
// is missing or cannot name an environment.
func envNameParameter(w http.ResponseWriter, r *http.Request) (string, bool) {
	envName := r.URL.Query().Get("name")
	if envName == "" {
		writeAPIError(w, http.StatusBadRequest, "name parameter is required")
		return "", false
	}
	if err := validEnvName(envName); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	return envName, true
}

// webEnvParameter loads the environment that the env parameter names, or
// answers the request when there is none.
func webEnvParameter(w http.ResponseWriter, r *http.Request) (Env, bool) {
	envName := r.URL.Query().Get("env")
	if envName == "" {
		writeAPIError(w, http.StatusBadRequest, "env parameter is required")
		return Env{}, false
	}
	if err := validEnvName(envName); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return Env{}, false
	}
	e, err := loadWebEnv(envName)
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(w, http.StatusNotFound, "environment not found")
		return Env{}, false
	case err != nil:
		writeAPIError(w, http.StatusInternalServerError, "failed to parse environment config")
		return Env{}, false
	}
	return e, true
}

// loadWebEnv loads an environment of the served project, the working
// directory, without writing its file.
func loadWebEnv(name string) (Env, error) {
	f, err := readProjectEnvFile("", name)
	if err != nil {
		return Env{}, err
	}
	return f.loadEnv()
}

// loadWebEnvMap loads an environment of the served project as the map
// applyTemplate renders from, without writing its file, and returns the path of
// the file.
func loadWebEnvMap(name string) (path string, envMap map[string]interface{}, err error) {
	f, err := readProjectEnvFile("", name)
	if err != nil {
		return "", nil, err
	}
	envMap, err = f.loadEnvMap()
	return f.Path, envMap, err
}

// webEnvExists reports whether name is an environment of the served project.
// One whose file cannot be read or parsed is.
func webEnvExists(name string) bool {
	if validEnvName(name) != nil {
		return false
	}
	_, err := readProjectEnvFile("", name)
	return !errors.Is(err, os.ErrNotExist)
}

// configUpdateRequest is the body of a save.
type configUpdateRequest struct {
	Content *string `json:"content"`
	// Digest is the one that came with the text the change was made from.
	// Without it the save is not checked against other writers.
	Digest *string `json:"digest"`
	// Mode "raw" stores Content as it is. Without a mode only the values that
	// differ from the file are changed.
	Mode *string `json:"mode"`
}

func updateEnvironmentConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	envName, ok := envNameParameter(w, r)
	if !ok {
		return
	}
	defer r.Body.Close()
	var req configUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	switch {
	case req.Content == nil:
		writeAPIError(w, http.StatusBadRequest, "content is required")
		return
	case req.Mode != nil && *req.Mode != "raw":
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("unknown mode %q: the only mode is \"raw\"", *req.Mode))
		return
	}

	saved, err := saveEnvironmentConfig("", envName, req)
	if err != nil {
		writeEnvFileError(w, err)
		return
	}
	saved.Message = "configuration updated successfully"
	writeJSON(w, http.StatusOK, saved)
}

// configUpdateResponse is the answer to a save.
type configUpdateResponse struct {
	Message string `json:"message"`
	// Digest is the one of the file after the save.
	Digest string `json:"digest"`
	// Backup is the copy of the file as it was before, when one was made.
	Backup string `json:"backup,omitempty"`
	// LostComments went with what the save removed. The backup has them.
	LostComments []commentNote `json:"lost_comments,omitempty"`
}

// saveEnvironmentConfig saves the text of a web editor.
func saveEnvironmentConfig(root, envName string, req configUpdateRequest) (saved configUpdateResponse, err error) {
	found, err := readProjectEnvFile(root, envName)
	if err != nil {
		return saved, err
	}
	err = withEnvYAMLLock(found.Root, func() error {
		f, err := readProjectEnvFile(root, envName)
		if err != nil {
			return err
		}
		if req.Digest != nil && *req.Digest != f.Digest.String() {
			return &yamledit.ChangedError{Path: f.Path}
		}
		options := envWriteOptions{Locked: true}
		var change yamlChange
		if req.Mode != nil {
			change, err = f.replaceText([]byte(*req.Content))
			// The text of a file that cannot be read may be all there is of
			// its data.
			_, unreadable := yamledit.Decode(f.Data)
			options.Backup = unreadable != nil
		} else {
			change, err = f.applyBrowserSave([]byte(*req.Content))
			options.Backup = len(change.Lost) > 0
		}
		var unsupported *yamledit.UnsupportedError
		if errors.As(err, &unsupported) {
			return &requestError{
				status: http.StatusUnprocessableEntity,
				code:   "yaml_unsupported",
				msg:    fmt.Sprintf("%s: %v. meroku cannot make this change without losing comments or formatting, so nothing was saved. Change the file in a text editor", f.Path, err),
			}
		}
		if err != nil {
			return fmt.Errorf("%s was not saved: %w", f.Path, err)
		}
		saved.Digest = yamledit.DigestOf(change.Data).String()
		if !change.changed() {
			return nil
		}
		saved.LostComments = f.commentNotes(change.Lost)
		saved.Backup, err = change.write(options)
		return err
	})
	return saved, err
}

// replaceText changes the whole text of the file to data, which must be a
// readable env YAML.
func (f envFile) replaceText(data []byte) (yamlChange, error) {
	if _, err := yamledit.Decode(data); err != nil {
		return yamlChange{}, fmt.Errorf("the posted text: %w", err)
	}
	return yamlChange{From: f, Data: data}, nil
}

type AccountInfo struct {
	Profile   string `json:"profile"`
	AccountID string `json:"accountId"`
	Region    string `json:"region"`
}

func getCurrentAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Always use the profile selected at startup
	accountInfo := AccountInfo{
		Profile: selectedAWSProfile,
	}

	// Get AWS account ID and region using the selected profile
	if selectedAWSProfile != "" {
		ctx := context.Background()
		cfg, err := config.LoadDefaultConfig(ctx,
			config.WithSharedConfigProfile(selectedAWSProfile),
		)
		if err == nil {
			stsClient := sts.NewFromConfig(cfg)
			identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
			if err == nil && identity.Account != nil {
				accountInfo.AccountID = *identity.Account
			}
			accountInfo.Region = cfg.Region
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(accountInfo)
}

// ECS-related structures
type ECSClusterInfo struct {
	ClusterName       string   `json:"clusterName"`
	ClusterArn        string   `json:"clusterArn"`
	Status            string   `json:"status"`
	RegisteredTasks   int32    `json:"registeredTasks"`
	RunningTasks      int32    `json:"runningTasks"`
	ActiveServices    int32    `json:"activeServices"`
	CapacityProviders []string `json:"capacityProviders"`
	ContainerInsights string   `json:"containerInsights"`
}

type ECSNetworkInfo struct {
	VPC               VPCInfo          `json:"vpc"`
	AvailabilityZones []string         `json:"availabilityZones"`
	Subnets           []SubnetInfo     `json:"subnets"`
	ServiceDiscovery  ServiceDiscovery `json:"serviceDiscovery"`
}

type VPCInfo struct {
	VpcId     string `json:"vpcId"`
	CidrBlock string `json:"cidrBlock"`
	State     string `json:"state"`
}

type SubnetInfo struct {
	SubnetId         string `json:"subnetId"`
	AvailabilityZone string `json:"availabilityZone"`
	CidrBlock        string `json:"cidrBlock"`
	AvailableIpCount int64  `json:"availableIpCount"`
	Type             string `json:"type"` // public or private
}

type ServiceDiscovery struct {
	NamespaceId   string `json:"namespaceId"`
	NamespaceName string `json:"namespaceName"`
	ServiceCount  int    `json:"serviceCount"`
}

type ECSServicesInfo struct {
	Services       []ServiceInfo `json:"services"`
	ScheduledTasks []TaskInfo    `json:"scheduledTasks"`
	EventTasks     []TaskInfo    `json:"eventTasks"`
	TotalTasks     int           `json:"totalTasks"`
}

type ServiceInfo struct {
	ServiceName    string `json:"serviceName"`
	Status         string `json:"status"`
	DesiredCount   int32  `json:"desiredCount"`
	RunningCount   int32  `json:"runningCount"`
	PendingCount   int32  `json:"pendingCount"`
	LaunchType     string `json:"launchType"`
	TaskDefinition string `json:"taskDefinition"`
}

type TaskInfo struct {
	TaskName     string `json:"taskName"`
	TaskType     string `json:"taskType"`
	Schedule     string `json:"schedule,omitempty"`
	EventPattern string `json:"eventPattern,omitempty"`
	Enabled      bool   `json:"enabled"`
}

func getAWSProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "Failed to get user home directory"})
		return
	}

	configPath := filepath.Join(homeDir, ".aws", "config")
	content, err := os.ReadFile(configPath)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "Failed to read AWS config file"})
		return
	}

	var profiles []string
	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[profile ") && strings.HasSuffix(line, "]") {
			profile := strings.TrimPrefix(line, "[profile ")
			profile = strings.TrimSuffix(profile, "]")
			profiles = append(profiles, profile)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(profiles)
}

func getECSClusterInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	envConfig, ok := webEnvParameter(w, r)
	if !ok {
		return
	}

	// Construct cluster name based on the pattern
	clusterName := fmt.Sprintf("%s_cluster_%s", envConfig.Project, envConfig.Env)

	// Get AWS config
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "failed to load AWS config"})
		return
	}

	// Get ECS cluster information
	ecsClient := ecs.NewFromConfig(cfg)
	clusterResult, err := ecsClient.DescribeClusters(ctx, &ecs.DescribeClustersInput{
		Clusters: []string{clusterName},
		Include:  []types.ClusterField{types.ClusterFieldStatistics, types.ClusterFieldSettings},
	})

	clusterInfo := ECSClusterInfo{
		ClusterName:       clusterName,
		CapacityProviders: []string{"FARGATE", "FARGATE_SPOT"},
	}

	if err == nil && len(clusterResult.Clusters) > 0 {
		cluster := clusterResult.Clusters[0]
		if cluster.ClusterArn != nil {
			clusterInfo.ClusterArn = *cluster.ClusterArn
		}
		if cluster.Status != nil {
			clusterInfo.Status = *cluster.Status
		}
		clusterInfo.RegisteredTasks = cluster.RegisteredContainerInstancesCount
		clusterInfo.RunningTasks = cluster.RunningTasksCount
		clusterInfo.ActiveServices = cluster.ActiveServicesCount
		if cluster.Settings != nil {
			for _, setting := range cluster.Settings {
				if setting.Name == "containerInsights" && setting.Value != nil {
					clusterInfo.ContainerInsights = *setting.Value
				}
			}
		}
		if cluster.CapacityProviders != nil {
			clusterInfo.CapacityProviders = cluster.CapacityProviders
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(clusterInfo)
}

func getECSNetworkInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	envConfig, ok := webEnvParameter(w, r)
	if !ok {
		return
	}

	clusterName := fmt.Sprintf("%s_cluster_%s", envConfig.Project, envConfig.Env)

	// Get AWS config
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "failed to load AWS config"})
		return
	}

	networkInfo := ECSNetworkInfo{
		AvailabilityZones: []string{},
		Subnets:           []SubnetInfo{},
	}

	// First, get the ECS service to find the subnets it's using
	ecsClient := ecs.NewFromConfig(cfg)
	servicesResult, err := ecsClient.ListServices(ctx, &ecs.ListServicesInput{
		Cluster: &clusterName,
	})

	var vpcId string
	var subnetIds []string

	if err == nil && len(servicesResult.ServiceArns) > 0 {
		// Get the first service details to find network configuration
		describeResult, err := ecsClient.DescribeServices(ctx, &ecs.DescribeServicesInput{
			Cluster:  &clusterName,
			Services: []string{servicesResult.ServiceArns[0]},
		})

		if err == nil && len(describeResult.Services) > 0 {
			service := describeResult.Services[0]
			if service.NetworkConfiguration != nil && service.NetworkConfiguration.AwsvpcConfiguration != nil {
				subnetIds = service.NetworkConfiguration.AwsvpcConfiguration.Subnets
			}
		}
	}

	ec2Client := ec2.NewFromConfig(cfg)

	// If we found subnets, get their details and VPC info
	if len(subnetIds) > 0 {
		subnetResult, err := ec2Client.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{
			SubnetIds: subnetIds,
		})

		if err == nil && len(subnetResult.Subnets) > 0 {
			// Get VPC ID from the first subnet
			vpcId = *subnetResult.Subnets[0].VpcId

			// Get VPC details
			vpcResult, err := ec2Client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
				VpcIds: []string{vpcId},
			})

			if err == nil && len(vpcResult.Vpcs) > 0 {
				vpc := vpcResult.Vpcs[0]
				networkInfo.VPC = VPCInfo{
					VpcId:     *vpc.VpcId,
					CidrBlock: *vpc.CidrBlock,
					State:     string(vpc.State),
				}
			}

			// Process subnet information
			azMap := make(map[string]bool)
			for _, subnet := range subnetResult.Subnets {
				subnetType := "private"
				if subnet.MapPublicIpOnLaunch != nil && *subnet.MapPublicIpOnLaunch {
					subnetType = "public"
				}

				subnetInfo := SubnetInfo{
					SubnetId:         *subnet.SubnetId,
					AvailabilityZone: *subnet.AvailabilityZone,
					CidrBlock:        *subnet.CidrBlock,
					AvailableIpCount: int64(*subnet.AvailableIpAddressCount),
					Type:             subnetType,
				}
				networkInfo.Subnets = append(networkInfo.Subnets, subnetInfo)
				azMap[*subnet.AvailabilityZone] = true
			}

			// Extract unique AZs
			for az := range azMap {
				networkInfo.AvailabilityZones = append(networkInfo.AvailabilityZones, az)
			}
		}
	} else if vpcId == "" {
		// If no services found, try to get the default VPC
		vpcResult, err := ec2Client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
			Filters: []ec2types.Filter{
				{
					Name:   aws.String("isDefault"),
					Values: []string{"true"},
				},
			},
		})

		if err == nil && len(vpcResult.Vpcs) > 0 {
			vpc := vpcResult.Vpcs[0]
			networkInfo.VPC = VPCInfo{
				VpcId:     *vpc.VpcId,
				CidrBlock: *vpc.CidrBlock,
				State:     string(vpc.State),
			}
			vpcId = *vpc.VpcId

			// Get all subnets for this VPC
			subnetResult, err := ec2Client.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{
				Filters: []ec2types.Filter{
					{
						Name:   aws.String("vpc-id"),
						Values: []string{vpcId},
					},
				},
			})

			if err == nil {
				azMap := make(map[string]bool)
				for _, subnet := range subnetResult.Subnets {
					subnetType := "private"
					if subnet.MapPublicIpOnLaunch != nil && *subnet.MapPublicIpOnLaunch {
						subnetType = "public"
					}

					subnetInfo := SubnetInfo{
						SubnetId:         *subnet.SubnetId,
						AvailabilityZone: *subnet.AvailabilityZone,
						CidrBlock:        *subnet.CidrBlock,
						AvailableIpCount: int64(*subnet.AvailableIpAddressCount),
						Type:             subnetType,
					}
					networkInfo.Subnets = append(networkInfo.Subnets, subnetInfo)
					azMap[*subnet.AvailabilityZone] = true
				}

				// Extract unique AZs
				for az := range azMap {
					networkInfo.AvailabilityZones = append(networkInfo.AvailabilityZones, az)
				}
			}
		}
	}

	// Get service discovery namespace info
	sdClient := servicediscovery.NewFromConfig(cfg)
	nsResult, err := sdClient.ListNamespaces(ctx, &servicediscovery.ListNamespacesInput{})

	if err == nil && len(nsResult.Namespaces) > 0 {
		// Look for the local namespace
		for _, ns := range nsResult.Namespaces {
			if ns.Name != nil && *ns.Name == "local" {
				networkInfo.ServiceDiscovery = ServiceDiscovery{
					NamespaceId:   *ns.Id,
					NamespaceName: *ns.Name,
				}

				// Get service count in this namespace
				servicesResult, err := sdClient.ListServices(ctx, &servicediscovery.ListServicesInput{
					Filters: []sdtypes.ServiceFilter{
						{
							Name:   sdtypes.ServiceFilterNameNamespaceId,
							Values: []string{*ns.Id},
						},
					},
				})
				if err == nil {
					networkInfo.ServiceDiscovery.ServiceCount = len(servicesResult.Services)
				}
				break
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(networkInfo)
}

func getECSServicesInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	envConfig, ok := webEnvParameter(w, r)
	if !ok {
		return
	}

	clusterName := fmt.Sprintf("%s_cluster_%s", envConfig.Project, envConfig.Env)

	// Get AWS config
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "failed to load AWS config"})
		return
	}

	ecsClient := ecs.NewFromConfig(cfg)

	// List all services in the cluster
	servicesResult, err := ecsClient.ListServices(ctx, &ecs.ListServicesInput{
		Cluster: &clusterName,
	})

	servicesInfo := ECSServicesInfo{
		Services:       []ServiceInfo{},
		ScheduledTasks: []TaskInfo{},
		EventTasks:     []TaskInfo{},
	}

	if err == nil && len(servicesResult.ServiceArns) > 0 {
		// Describe services to get details
		describeResult, err := ecsClient.DescribeServices(ctx, &ecs.DescribeServicesInput{
			Cluster:  &clusterName,
			Services: servicesResult.ServiceArns,
		})

		if err == nil {
			for _, service := range describeResult.Services {
				serviceInfo := ServiceInfo{
					ServiceName:  *service.ServiceName,
					Status:       *service.Status,
					DesiredCount: service.DesiredCount,
					RunningCount: service.RunningCount,
					PendingCount: service.PendingCount,
					LaunchType:   string(service.LaunchType),
				}
				if service.TaskDefinition != nil {
					// Extract just the task definition name from the ARN
					parts := strings.Split(*service.TaskDefinition, "/")
					if len(parts) > 0 {
						serviceInfo.TaskDefinition = parts[len(parts)-1]
					}
				}
				servicesInfo.Services = append(servicesInfo.Services, serviceInfo)
			}
		}
	}

	// Add scheduled tasks from config
	if envConfig.ScheduledTasks != nil {
		for _, task := range envConfig.ScheduledTasks {
			servicesInfo.ScheduledTasks = append(servicesInfo.ScheduledTasks, TaskInfo{
				TaskName: task.Name,
				TaskType: "scheduled",
				Schedule: task.Schedule,
				Enabled:  true,
			})
		}
	}

	// Add event tasks from config
	if envConfig.EventProcessorTasks != nil {
		for _, task := range envConfig.EventProcessorTasks {
			servicesInfo.EventTasks = append(servicesInfo.EventTasks, TaskInfo{
				TaskName:     task.Name,
				TaskType:     "event",
				EventPattern: task.RuleName,
				Enabled:      true,
			})
		}
	}

	// Calculate total tasks
	servicesInfo.TotalTasks = len(servicesInfo.Services) + len(servicesInfo.ScheduledTasks) + len(servicesInfo.EventTasks)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(servicesInfo)
}

// ECR Sources and Configuration structures
type ECRSource struct {
	Name            string              `json:"name"`
	AccountID       string              `json:"account_id"`
	Region          string              `json:"region"`
	ECRStrategy     string              `json:"ecr_strategy"`
	TrustedAccounts []ECRTrustedAccount `json:"trusted_accounts"`
}

type ECRSourcesResponse struct {
	Sources []ECRSource `json:"sources"`
}

type ConfigureCrossAccountECRRequest struct {
	SourceEnv string `json:"source_env"`
	TargetEnv string `json:"target_env"`
}

type ConfigureCrossAccountECRResponse struct {
	Success       bool     `json:"success"`
	ModifiedFiles []string `json:"modified_files"`
	SourceEnv     struct {
		Name      string `json:"name"`
		AccountID string `json:"account_id"`
		Region    string `json:"region"`
	} `json:"source_env"`
	TargetEnv struct {
		Name      string `json:"name"`
		AccountID string `json:"account_id"`
		Region    string `json:"region"`
	} `json:"target_env"`
	NextSteps []string `json:"next_steps"`
}

// isValidAWSAccountID validates that an AWS account ID is a 12-digit number
func isValidAWSAccountID(accountID string) bool {
	if len(accountID) != 12 {
		return false
	}
	for _, ch := range accountID {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// getECRSources returns all environments with local ECR strategy
func getECRSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// The page counts and searches both lists, so neither may be null.
	sources := []ECRSource{}

	names, _, err := projectEnvFiles(".")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: err.Error()})
		return
	}

	for _, envName := range names {
		// Load the environment config
		envConfig, err := loadWebEnv(envName)
		if err != nil {
			continue // Skip files that can't be loaded
		}

		// Only include environments with local ECR strategy
		if envConfig.ECRStrategy == "local" && envConfig.AccountID != "" {
			source := ECRSource{
				Name:            envName,
				AccountID:       envConfig.AccountID,
				Region:          envConfig.Region,
				ECRStrategy:     envConfig.ECRStrategy,
				TrustedAccounts: append([]ECRTrustedAccount{}, envConfig.ECRTrustedAccounts...),
			}

			sources = append(sources, source)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ECRSourcesResponse{Sources: sources})
}

// configureCrossAccountECR configures cross-account ECR access between two environments
func configureCrossAccountECR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	defer r.Body.Close()
	var req ConfigureCrossAccountECRRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.SourceEnv == "" || req.TargetEnv == "" {
		writeAPIError(w, http.StatusBadRequest, "source_env and target_env are required")
		return
	}
	if req.SourceEnv == req.TargetEnv {
		writeAPIError(w, http.StatusBadRequest, "source and target environments must be different")
		return
	}

	connected, err := connectCrossAccountECR("", req.SourceEnv, req.TargetEnv)
	if err != nil {
		writeEnvFileError(w, err)
		return
	}

	deployTarget := "Deploy target environment first, so it can accept image events"
	if connected.Target.RemoveDeployFunction {
		deployTarget = "Deploy target environment"
	}
	response := ConfigureCrossAccountECRResponse{
		Success:       true,
		ModifiedFiles: connected.Written,
		NextSteps: []string{
			fmt.Sprintf("1. Generate Terraform configuration: make infra-gen-%s", req.TargetEnv),
			fmt.Sprintf("2. %s: make infra-apply env=%s", deployTarget, req.TargetEnv),
			fmt.Sprintf("3. Generate Terraform configuration: make infra-gen-%s", req.SourceEnv),
			fmt.Sprintf("4. Deploy source environment: make infra-apply env=%s", req.SourceEnv),
			"5. Verify cross-account access is working",
		},
	}
	source, target := connected.Source, connected.Target
	response.SourceEnv.Name = source.Env
	response.SourceEnv.AccountID = source.AccountID
	response.SourceEnv.Region = source.Region
	response.TargetEnv.Name = target.Env
	response.TargetEnv.AccountID = target.AccountID
	response.TargetEnv.Region = target.Region
	writeJSON(w, http.StatusOK, response)
}

// ecrConnection is a pair of environments of which Target pulls its images from
// the registry of Source.
type ecrConnection struct {
	Source, Target Env      // as their YAMLs say
	Written        []string // the files that changed
}

// connectCrossAccountECR makes environment target use the ECR registry of
// environment source, and source trust target. It changes only the keys that
// say so. A repeated call finds nothing to change.
func connectCrossAccountECR(root, source, target string) (ecrConnection, error) {
	c := ecrConnection{Written: []string{}}
	paths := map[string]string{}
	var lockRoot string
	for _, env := range []struct{ role, name string }{{"source", source}, {"target", target}} {
		if err := validEnvName(env.name); err != nil {
			return c, &requestError{status: http.StatusBadRequest, msg: err.Error()}
		}
		f, err := readProjectEnvFile(root, env.name)
		if errors.Is(err, os.ErrNotExist) {
			return c, &requestError{status: http.StatusNotFound, msg: fmt.Sprintf("%s environment not found: %v", env.role, err)}
		}
		if err != nil {
			return c, err
		}
		// The keys below belong to the current schema.
		if _, err := migrateEnvFile(f.Path, os.Stdout); err != nil {
			return c, err
		}
		paths[env.role], lockRoot = f.Path, f.Root
	}

	err := withEnvYAMLLock(lockRoot, func() error {
		sourceFile, sourceData, err := readECREnv(paths["source"], &c.Source)
		if err != nil {
			return err
		}
		if c.Source.ECRStrategy != "local" {
			return &requestError{status: http.StatusBadRequest, msg: "source environment must have ecr_strategy: local"}
		}
		if err := checkECRAccount("source", c.Source); err != nil {
			return err
		}
		targetFile, targetData, err := readECREnv(paths["target"], &c.Target)
		if err != nil {
			return err
		}
		if err := checkECRAccount("target", c.Target); err != nil {
			return err
		}

		sourceChange, err := sourceFile.applyEdits(trustECRTarget(c.Source, sourceData, c.Target))
		if err != nil {
			return fmt.Errorf("%s: %w. Nothing was saved", sourceFile.Path, err)
		}
		targetChange, err := targetFile.applyEdits(useECROf(c.Source, targetData))
		if err != nil {
			return fmt.Errorf("%s: %w. Nothing was saved", targetFile.Path, err)
		}

		// The source goes first. Its trust alone breaks nothing, while a target
		// that names a registry which does not trust it cannot pull images.
		for _, change := range []yamlChange{sourceChange, targetChange} {
			if !change.changed() {
				continue
			}
			if _, err := change.write(envWriteOptions{Locked: true}); err != nil {
				return unfinishedECRError(c.Written, change.From.Path, err)
			}
			c.Written = append(c.Written, change.From.Path)
		}
		return nil
	})
	return c, err
}

func unfinishedECRError(written []string, failed string, err error) error {
	if len(written) == 0 {
		return fmt.Errorf("%s could not be saved, and nothing was changed: %w", failed, err)
	}
	return &requestError{
		status: http.StatusInternalServerError,
		msg: fmt.Sprintf("%s was saved, but %s could not be: %v. Send the same request again to finish; what is saved already is kept",
			strings.Join(written, ", "), failed, err),
	}
}

// readECREnv reads an env YAML as its file, its data and its Env. The Env holds
// what the file says, without the profile and region of the session.
func readECREnv(path string, env *Env) (envFile, map[string]interface{}, error) {
	f, err := readEnvFileAt(path)
	if err != nil {
		return f, nil, err
	}
	data, err := f.decode()
	if err != nil {
		return f, nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := yaml.Unmarshal(f.Data, env); err != nil {
		return f, nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, data, nil
}

func checkECRAccount(role string, env Env) error {
	if env.AccountID == "" {
		return &requestError{status: http.StatusBadRequest, msg: role + " environment must have account_id configured"}
	}
	if !isValidAWSAccountID(env.AccountID) {
		return &requestError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid %s account ID format (must be 12 digits): %s", role, env.AccountID)}
	}
	return nil
}

// useECROf returns the edits that make an environment with the given data pull
// its images from the registry of source.
func useECROf(source Env, data map[string]interface{}) []yamledit.Edit {
	var edits []yamledit.Edit
	set := func(key string, value interface{}) {
		if old, exists := data[key]; !exists || old != value {
			edits = append(edits, yamledit.Edit{Op: yamledit.Set, Path: yamledit.Keys(key), Value: value})
		}
	}
	set("ecr_strategy", "cross_account")
	set("ecr_account_id", source.AccountID)
	if source.Region != "" {
		set("ecr_account_region", source.Region)
	} else if _, exists := data["ecr_account_region"]; exists {
		edits = append(edits, yamledit.Edit{Op: yamledit.Remove, Path: yamledit.Keys("ecr_account_region")})
	}
	// Only the deploy function reads the events, and generate refuses the pair.
	if data["remove_deploy_function"] != true {
		set("ecr_image_events", true)
	}
	return edits
}

// trustECRTarget returns the edits that let target pull images from the
// registry of source, whose YAML holds data, and receive its image events
// unless target has no deploy function to read them.
func trustECRTarget(source Env, data map[string]interface{}, target Env) []yamledit.Edit {
	list := yamledit.Keys("ecr_trusted_accounts")
	for i, trusted := range source.ECRTrustedAccounts {
		if trusted.AccountID != target.AccountID || trusted.Env != target.Env {
			continue
		}
		if trusted.ForwardImageEvents || target.RemoveDeployFunction {
			return nil
		}
		path := list.Append(yamledit.Index(i), yamledit.Key("forward_image_events"))
		return []yamledit.Edit{{Op: yamledit.Set, Path: path, Value: true}}
	}

	entry := map[string]interface{}{
		"account_id": target.AccountID,
		"env":        target.Env,
		"region":     target.Region,
	}
	if !target.RemoveDeployFunction {
		entry["forward_image_events"] = true
	}
	if entries, _ := data["ecr_trusted_accounts"].([]interface{}); len(entries) > 0 {
		return []yamledit.Edit{{Op: yamledit.Insert, Path: list.Append(yamledit.Index(len(entries))), Value: entry}}
	}
	return []yamledit.Edit{{Op: yamledit.Set, Path: list, Value: []interface{}{entry}}}
}

// checkECRTrustPolicyDeployedInAWS checks if ECR repository policy is actually deployed in AWS
// by making real AWS API call to GetRepositoryPolicy
func checkECRTrustPolicyDeployedInAWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		SourceEnv     string `json:"source_env"`     // Environment with ECR repository (e.g., "dev")
		TargetAccount string `json:"target_account"` // Account ID to check trust for (e.g., "234567890123")
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(ErrorResponse{Error: err.Error()})
		return
	}
	defer r.Body.Close()

	// Validate inputs
	if req.SourceEnv == "" || req.TargetAccount == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "source_env and target_account are required"})
		return
	}

	// Validate target account ID format
	if !isValidAWSAccountID(req.TargetAccount) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(ErrorResponse{Error: fmt.Sprintf("invalid target account ID format: %s", req.TargetAccount)})
		return
	}

	// Load source environment
	sourceEnv, err := loadWebEnv(req.SourceEnv)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(ErrorResponse{Error: fmt.Sprintf("source environment not found: %v", err)})
		return
	}

	// Check if source has local ECR
	if sourceEnv.ECRStrategy != "local" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(ErrorResponse{Error: "source environment does not have local ECR strategy"})
		return
	}

	// Create AWS config with the source environment's profile
	ctx := context.Background()
	var cfg aws.Config

	if sourceEnv.AWSProfile != "" {
		cfg, err = config.LoadDefaultConfig(ctx,
			config.WithRegion(sourceEnv.Region),
			config.WithSharedConfigProfile(sourceEnv.AWSProfile),
		)
	} else {
		cfg, err = config.LoadDefaultConfig(ctx,
			config.WithRegion(sourceEnv.Region),
		)
	}

	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: fmt.Sprintf("failed to load AWS config: %v", err)})
		return
	}

	// Create ECR client
	ecrClient := ecr.NewFromConfig(cfg)

	// Get repository policy for backend repository
	repositoryName := fmt.Sprintf("%s_backend", sourceEnv.Project)
	policyOutput, err := ecrClient.GetRepositoryPolicy(ctx, &ecr.GetRepositoryPolicyInput{
		RepositoryName: aws.String(repositoryName),
	})

	if err != nil {
		// Repository policy might not exist yet (not deployed)
		if strings.Contains(err.Error(), "RepositoryPolicyNotFoundException") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"deployed":      false,
				"has_trust_for": false,
				"repository":    repositoryName,
				"reason":        "ECR repository policy not found in AWS",
			})
			return
		}

		// Repository itself might not exist
		if strings.Contains(err.Error(), "RepositoryNotFoundException") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"deployed":      false,
				"has_trust_for": false,
				"repository":    repositoryName,
				"reason":        "ECR repository not found in AWS",
			})
			return
		}

		// Other AWS errors
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(ErrorResponse{Error: fmt.Sprintf("AWS API error: %v", err)})
		return
	}

	// Policy exists, now check if target account is in the trusted principals
	hasTrust := false
	if policyOutput.PolicyText != nil {
		policyText := *policyOutput.PolicyText

		// Check if target account ARN is in the policy
		// The policy should contain: "arn:aws:iam::TARGET_ACCOUNT:root"
		targetARN := fmt.Sprintf("arn:aws:iam::%s:root", req.TargetAccount)

		if strings.Contains(policyText, targetARN) {
			hasTrust = true
		}
	}

	// Return result
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"deployed":       true,
		"has_trust_for":  hasTrust,
		"repository":     repositoryName,
		"target_account": req.TargetAccount,
	})
}

// ============================================================================
// Custom Terraform Extensions API
// ============================================================================
