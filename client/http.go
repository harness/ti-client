// Copyright 2021 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff"
	v2types "github.com/harness/ti-client/chrysalis/types"
	ittypes "github.com/harness/ti-client/it/types"
	"github.com/harness/ti-client/types"
)

var _ Client = (*HTTPClient)(nil)

const (
	dbEndpoint            = "/reports/write?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&report=%s&repo=%s&sha=%s&commitLink=%s&parentUniqueId=%s"
	testEndpoint          = "/tests/select?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&repo=%s&sha=%s&source=%s&target=%s&parentUniqueId=%s"
	cgEndpoint            = "/tests/uploadcg?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&repo=%s&sha=%s&source=%s&target=%s&timeMs=%d&schemaVersion=1.1&parentUniqueId=%s"
	cgEndpointFailedTest  = "/tests/uploadcg?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&repo=%s&sha=%s&source=%s&target=%s&timeMs=%d&hasFailedTests=true&parentUniqueId=%s"
	getTestsTimesEndpoint = "/tests/timedata?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&parentUniqueId=%s&buildStartTime=%d&enableAverages=%t"
	agentEndpoint         = "/agents/link?accountId=%s&language=%s&os=%s&arch=%s&framework=%s&version=%s&buildenv=%s&parentUniqueId=%s"
	commitInfoEndpoint    = "/vcs/commitinfo?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&repo=%s&branch=%s&parentUniqueId=%s"
	mlSelectTestsEndpoint = "/ml/tests/select?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&repo=%s&sha=%s&source=%s&target=%s&mlKey=%s&commitLink=%s&parentUniqueId=%s"
	summaryEndpoint       = "/reports/summary?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&report=%s&parentUniqueId=%s"
	testCasesEndpoint     = "/reports/test_cases?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&report=%s&testCaseSearchTerm=%s&sort=%s&order=%s&pageIndex=%s&pageSize=%s&suite_name=%s&parentUniqueId=%s"
	testCasesEndpointV2   = "/reports/test_cases_v2?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&report=%s&testCaseSearchTerm=%s&sort=%s&order=%s&pageIndex=%s&pageSize=%s&suite_name=%s"
	healthzEndpoint       = "/healthz"
	// savings
	savingsEndpoint = "/savings?accountId=%s&orgId=%s&projectId=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&repo=%s&featureName=%s&featureState=%s&timeMs=%s&parentUniqueId=%s"

	// chrysalis (v2)
	uploadcgEndpoint         = "/v2/uploadcg?accountId=%s&orgId=%s&projectId=%s&repo=%s&pipelineId=%s&buildId=%s&stageId=%s&stepId=%s&timeMs=%d&sourceBranch=%s&targetBranch=%s&parentUniqueId=%s"
	uploadITCgEndpoint       = "/it/uploadcg?accountId=%s&cgId=%s"
	selectITEndpoint         = "/it/select?accountId=%s"
	skipTestsEndpoint        = "/v2/select?accountId=%s&orgId=%s&projectId=%s&repo=%s&parentUniqueId=%s&coverageEnabled=%t"
	selectAndSplitEndpoint   = "/v2/select-and-split?accountId=%s&orgId=%s&projectId=%s&repo=%s&pipelineId=%s&buildId=%s&parentUniqueId=%s&coverageEnabled=%t"
	stageBatchEndpoint       = "/v2/stage-batch?accountId=%s&orgId=%s&projectId=%s&repo=%s&pipelineId=%s&buildId=%s&parentUniqueId=%s"
	quarantinedTestsEndpoint = "/test-management/quarantined?accountId=%s&orgId=%s&projectId=%s&repo=%s"
)

const (
	// disableCoverageEnvVar is set by hcli (via the --disable-coverage flag) to
	// signal that code coverage collection is disabled for this run.
	disableCoverageEnvVar = "HTX_DISABLE_COVERAGE"
	// coverageEnabledEnvVar is the same variable the language agents gate on, so
	// that one signal decides both what the agents collect and what we tell
	// ti-service to expect.
	coverageEnabledEnvVar = "TI_COVERAGE_ENABLED"
)

// coverageEnabled reports whether code coverage is being collected. It is
// forwarded to the V2 selection endpoints as the coverageEnabled query param so
// ti-service validates the skip list against the Coverage Server.
//
// Coverage is OPT-IN, matching the agents: a caller that sets nothing gets false.
// This client is embedded in several services, and only hcli actually arranges for
// coverage to be collected -- reporting true for everyone else would tell
// ti-service to validate skip lists against coverage that no one is producing.
func coverageEnabled() bool {
	if os.Getenv(disableCoverageEnvVar) != "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(coverageEnabledEnvVar))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// defaultClient is the default http.Client.
var defaultClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// NewHTTPClient returns a new HTTPClient with optional mTLS and custom root certificates.
func NewHTTPClient(endpoint, token, accountID, orgID, projectID, pipelineID, buildID, stageID, repo, sha, commitLink string, skipverify bool, additionalCertsDir, base64MtlsClientCert, base64MtlsClientCertKey, parentUniqueID string) *HTTPClient {
	endpoint = strings.TrimSuffix(endpoint, "/")
	client := &HTTPClient{
		Endpoint:       endpoint,
		Token:          token,
		AccountID:      accountID,
		OrgID:          orgID,
		ProjectID:      projectID,
		PipelineID:     pipelineID,
		BuildID:        buildID,
		StageID:        stageID,
		Repo:           repo,
		Sha:            sha,
		CommitLink:     commitLink,
		SkipVerify:     skipverify,
		ParentUniqueID: parentUniqueID,
	}

	// Load mTLS certificates if available
	mtlsEnabled, mtlsCerts := loadMTLSCerts(base64MtlsClientCert, base64MtlsClientCertKey, "/etc/mtls/client.crt", "/etc/mtls/client.key")

	// Load custom root CAs if additional certificates directory is provided
	rootCAs := loadRootCAs(additionalCertsDir)

	// Only create HTTP client if needed (mTLS, additional certs, or skipverify)
	if skipverify || rootCAs != nil || mtlsEnabled {
		client.Client = clientWithTLSConfig(skipverify, rootCAs, mtlsEnabled, mtlsCerts)
	}

	return client
}

// loadMTLSCerts determines the source of mTLS certificates based on base64 strings or file paths
func loadMTLSCerts(base64Cert, base64Key, defaultCertFile, defaultKeyFile string) (bool, tls.Certificate) {

	// Attempt to load from base64 strings
	if base64Cert != "" && base64Key != "" {
		cert, err := loadCertsFromBase64(base64Cert, base64Key)
		if err == nil {
			return true, cert
		}
		fmt.Printf("failed to load mTLS certs from base64, error: %s\n", err)
	}

	// Fallback to default paths
	return loadMTLSCertsFromFiles(defaultCertFile, defaultKeyFile)
}

// loadCertsFromBase64 loads certificates from base64-encoded strings
func loadCertsFromBase64(certBase64, keyBase64 string) (tls.Certificate, error) {
	certBytes, err := base64.StdEncoding.DecodeString(certBase64)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to decode base64 certificate: %w", err)
	}
	keyBytes, err := base64.StdEncoding.DecodeString(keyBase64)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to decode base64 key: %w", err)
	}
	return tls.X509KeyPair(certBytes, keyBytes)
}

// loadMTLSCertsFromFiles loads mTLS certificates from file paths
func loadMTLSCertsFromFiles(certFile, keyFile string) (bool, tls.Certificate) {
	if fileExists(certFile) && fileExists(keyFile) {
		mtlsCerts, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			fmt.Printf("failed to load mTLS cert/key pair, error: %s\n", err)
			return false, tls.Certificate{}
		}
		return true, mtlsCerts
	}
	return false, tls.Certificate{}
}

// loadRootCAs loads custom root CAs from the provided directory
func loadRootCAs(additionalCertsDir string) *x509.CertPool {
	if additionalCertsDir == "" {
		return nil
	}

	rootCAs, _ := x509.SystemCertPool()
	if rootCAs == nil {
		rootCAs = x509.NewCertPool()
	}

	fmt.Printf("additional certs dir to allow: %s\n", additionalCertsDir)

	files, err := os.ReadDir(additionalCertsDir)
	if err != nil {
		fmt.Printf("could not read directory %s, error: %s\n", additionalCertsDir, err)
		return rootCAs
	}

	// Go through all certs in this directory and add them to the global certs
	for _, f := range files {
		path := filepath.Join(additionalCertsDir, f.Name())
		fmt.Printf("trying to add certs at: %s to root certs\n", path)
		// Create TLS config using cert PEM
		rootPem, err := os.ReadFile(path)
		if err != nil {
			fmt.Printf("could not read certificate file (%s), error: %s\n", path, err.Error())
			continue
		}
		// Append certs to the global certs
		ok := rootCAs.AppendCertsFromPEM(rootPem)
		if !ok {
			fmt.Printf("error adding cert (%s) to pool, please check format of the certs provided.\n", path)
			continue
		}
		fmt.Printf("successfully added cert at: %s to root certs\n", path)
	}
	return rootCAs
}

// clientWithTLSConfig creates an HTTP client with the provided TLS settings
func clientWithTLSConfig(skipverify bool, rootCAs *x509.CertPool, mtlsEnabled bool, cert tls.Certificate) *http.Client {
	config := &tls.Config{
		InsecureSkipVerify: skipverify,
	}
	// Only use rootCAs if skipverify is false
	if !skipverify && rootCAs != nil {
		config.RootCAs = rootCAs
	}
	if mtlsEnabled {
		fmt.Println("setting mTLS Client Certs in TI Service Client")
		config.Certificates = []tls.Certificate{cert}
	}
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			TLSClientConfig: config,
		},
	}
}

func fileExists(filename string) bool {
	info, err := os.Stat(filename)
	return err == nil && !info.IsDir()
}

// HTTPClient provides an http service client.
type HTTPClient struct {
	Client         *http.Client
	Endpoint       string // Example: http://localhost:port
	Token          string
	AccountID      string
	OrgID          string
	ProjectID      string
	PipelineID     string
	BuildID        string
	StageID        string
	Repo           string
	// Optional coverage repository identity matching `hcli cov upload`.
	// When set, these are forwarded on V2 selection endpoints so ti-service
	// does not have to guess the Coverage Server repository from Repo.
	RepoProvider   string
	RepoOwner      string
	RepoIdentifier string
	Sha            string
	CommitLink     string
	SkipVerify     bool
	ParentUniqueID string
}

func (c *HTTPClient) appendRepoIdentityQuery(basePath string) string {
	if c.RepoProvider == "" && c.RepoOwner == "" && c.RepoIdentifier == "" {
		return basePath
	}
	var b strings.Builder
	b.WriteString(basePath)
	if c.RepoProvider != "" {
		b.WriteString("&repoProvider=")
		b.WriteString(url.QueryEscape(c.RepoProvider))
	}
	if c.RepoOwner != "" {
		b.WriteString("&repoOwner=")
		b.WriteString(url.QueryEscape(c.RepoOwner))
	}
	if c.RepoIdentifier != "" {
		b.WriteString("&repoIdentifier=")
		b.WriteString(url.QueryEscape(c.RepoIdentifier))
	}
	return b.String()
}

// Write writes test results to the TI server
func (c *HTTPClient) Write(ctx context.Context, stepID, report string, tests []*types.TestCase) error {
	if err := c.validateWriteArgs(stepID, report); err != nil {
		return err
	}
	path := fmt.Sprintf(dbEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, report, c.Repo, c.Sha, c.CommitLink, c.ParentUniqueID)
	backoff := createBackoff(10 * 60 * time.Second)
	_, err := c.retryWithOptions(ctx, c.Endpoint+path, "POST", c.Sha, &tests, nil, false, false, backoff, true) //nolint:bodyclose
	return err
}

// DownloadLink returns a list of links where the relevant agent artifacts can be downloaded
func (c *HTTPClient) DownloadLink(ctx context.Context, language, os, arch, framework, version, env string) ([]types.DownloadLink, error) {
	var resp []types.DownloadLink
	if err := c.validateDownloadLinkArgs(language); err != nil {
		return resp, err
	}
	path := fmt.Sprintf(agentEndpoint, c.AccountID, language, os, arch, framework, version, env, c.ParentUniqueID)
	backoff := createBackoff(5 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "GET", "", nil, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

// SelectTests returns a list of tests which should be run intelligently
func (c *HTTPClient) SelectTests(ctx context.Context, stepID, source, target string, in *types.SelectTestsReq, failedTestRerunEnabled bool) (types.SelectTestsResp, error) {
	var resp types.SelectTestsResp
	if err := c.validateSelectTestsArgs(stepID, source, target); err != nil {
		return resp, err
	}
	path := fmt.Sprintf(testEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, c.Repo, c.Sha, source, target, c.ParentUniqueID)
	if failedTestRerunEnabled {
		path += "&failedTestRerunEnabled=true"
	}
	backoff := createBackoff(10 * 60 * time.Second)
	_, err := c.retryWithOptions(ctx, c.Endpoint+path, "POST", c.Sha, in, &resp, false, false, backoff, true) //nolint:bodyclose
	return resp, err
}

func (c *HTTPClient) UploadCgFailedTest(ctx context.Context, stepID, source, target string, timeMs int64, cg []byte) error {
	return c.uploadCGInternal(ctx, stepID, source, target, timeMs, cg, cgEndpointFailedTest)
}

// UploadCg uploads avro encoded callgraph to server
func (c *HTTPClient) UploadCg(ctx context.Context, stepID, source, target string, timeMs int64, cg []byte, failedTestRerunEnabled bool) error {
	cgEndpointFF := cgEndpoint
	if failedTestRerunEnabled {
		cgEndpointFF = cgEndpoint + "&failedTestRerunEnabled=true"
	}

	return c.uploadCGInternal(ctx, stepID, source, target, timeMs, cg, cgEndpointFF)
}

// UploadCgV2 uploads JSON payload to /uploadcg endpoint
func (c *HTTPClient) UploadCgV2(ctx context.Context, uploadCgRequest v2types.UploadCgRequest, stepID string, timeMs int64, sourceBranch string, targetBranch string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	backoff := createBackoff(45 * 60 * time.Second)
	path := fmt.Sprintf(uploadcgEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.Repo, c.PipelineID, c.BuildID, c.StageID, stepID, timeMs, sourceBranch, targetBranch, c.ParentUniqueID)
	_, err := c.retryWithOptions(ctx, c.Endpoint+path, "POST", "", uploadCgRequest, nil, false, true, backoff, true) //nolint:bodyclose
	return err
}

// UploadITCg uploads gzipped integration test callgraph to ti-service.
// cgId is the dedup key for idempotent uploads. payload must be pre-gzipped by caller.
func (c *HTTPClient) UploadITCg(ctx context.Context, payload []byte, cgId string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	backoff := createBackoff(45 * 60 * time.Second)

	// Pass raw bytes (not an io.Reader) so retryWithOptions can build a fresh
	// bytes.Reader on every attempt. Reusing a single reader would silently
	// send an empty body after the first attempt consumed it.
	path := fmt.Sprintf(uploadITCgEndpoint, c.AccountID, cgId)
	_, err := c.retry(ctx, c.Endpoint+path, "POST", "", payload, nil, true, true, backoff) //nolint:bodyclose
	return err
}

// SelectIT posts checksums + discovered deployments to /it/select and returns
// skip/failed lists. accountId is taken from the client; only that query param
// is required by the ti-service handler.
func (c *HTTPClient) SelectIT(ctx context.Context, req ittypes.SelectITRequest) (types.SkipTestResponse, error) {
	var resp types.SkipTestResponse
	if err := c.validateTiArgs(); err != nil {
		return resp, err
	}

	path := fmt.Sprintf(selectITEndpoint, c.AccountID)
	_, err := c.doWithOptions(ctx, c.Endpoint+path, "POST", "", req, &resp, false) //nolint:bodyclose
	return resp, err
}

func (c *HTTPClient) uploadCGInternal(ctx context.Context, stepID, source, target string, timeMs int64, cg []byte, endpoint string) error {
	if err := c.validateUploadCgArgs(stepID, source, target); err != nil {
		return err
	}
	path := fmt.Sprintf(endpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, c.Repo, c.Sha, source, target, timeMs, c.ParentUniqueID)
	backoff := createBackoff(45 * 60 * time.Second)
	_, err := c.retryWithOptions(ctx, c.Endpoint+path, "POST", c.Sha, &cg, nil, false, true, backoff, true) //nolint:bodyclose
	return err
}

// GetTestTimes gets test timing data
func (c *HTTPClient) GetTestTimes(ctx context.Context, stepID string, in *types.GetTestTimesReq, buildStartTime int64, enableAverages bool) (types.GetTestTimesResp, error) {
	var resp types.GetTestTimesResp
	if err := c.validateGetTestTimesArgs(); err != nil {
		return resp, err
	}
	path := fmt.Sprintf(getTestsTimesEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, c.ParentUniqueID, buildStartTime, enableAverages)
	backoff := createBackoff(10 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "POST", "", in, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

// UploadCg uploads avro encoded callgraph to server
func (c *HTTPClient) CommitInfo(ctx context.Context, stepID, branch string) (types.CommitInfoResp, error) {
	var resp types.CommitInfoResp
	if err := c.validateCommitInfoArgs(stepID, branch); err != nil {
		return resp, err
	}
	path := fmt.Sprintf(commitInfoEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, c.Repo, branch, c.ParentUniqueID)
	backoff := createBackoff(5 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "GET", "", nil, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

// UploadCg uploads avro encoded callgraph to server
func (c *HTTPClient) MLSelectTests(ctx context.Context, stepID, mlKey, source, target string, in *types.MLSelectTestsRequest) (types.SelectTestsResp, error) {
	var resp types.SelectTestsResp
	if err := c.validateMLSelectTestArgs(); err != nil {
		return resp, err
	}
	path := fmt.Sprintf(mlSelectTestsEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, c.Repo, c.Sha, source, target, mlKey, c.CommitLink, c.ParentUniqueID)
	_, err := c.do(ctx, c.Endpoint+path, "POST", "", in, &resp) //nolint:bodyclose
	return resp, err
}

func (c *HTTPClient) Summary(ctx context.Context, summaryRequest types.SummaryRequest) (types.SummaryResponse, error) {
	var resp types.SummaryResponse
	if err := c.validateMLSelectTestArgs(); err != nil {
		return resp, err
	}

	c.SetBasicArguments(&summaryRequest)

	path := fmt.Sprintf(summaryEndpoint, c.AccountID, summaryRequest.OrgID, summaryRequest.ProjectID, summaryRequest.PipelineID, summaryRequest.BuildID, summaryRequest.StageID, summaryRequest.StepID, summaryRequest.ReportType, c.ParentUniqueID)
	backoff := createBackoff(5 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "GET", "", nil, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

func (c *HTTPClient) GetTestCases(ctx context.Context, testCasesRequest types.TestCasesRequest, multisearch bool) (types.TestCases, error) {
	var resp types.TestCases
	if err := c.validateMLSelectTestArgs(); err != nil {
		return resp, err
	}

	c.SetBasicArguments(&testCasesRequest.BasicInfo)

	path := fmt.Sprintf(testCasesEndpoint, c.AccountID, testCasesRequest.BasicInfo.OrgID, testCasesRequest.BasicInfo.ProjectID, testCasesRequest.BasicInfo.PipelineID, testCasesRequest.BasicInfo.BuildID, testCasesRequest.BasicInfo.StageID, testCasesRequest.BasicInfo.StepID, testCasesRequest.BasicInfo.ReportType, testCasesRequest.TestCaseSearchTerm, testCasesRequest.Sort, testCasesRequest.Order, testCasesRequest.PageIndex, testCasesRequest.PageSize, testCasesRequest.SuiteName, c.ParentUniqueID)
	if multisearch {
		path = fmt.Sprintf(testCasesEndpointV2, c.AccountID, testCasesRequest.BasicInfo.OrgID, testCasesRequest.BasicInfo.ProjectID, testCasesRequest.BasicInfo.PipelineID, testCasesRequest.BasicInfo.BuildID, testCasesRequest.BasicInfo.StageID, testCasesRequest.BasicInfo.StepID, testCasesRequest.BasicInfo.ReportType, testCasesRequest.TestCaseSearchTerm, testCasesRequest.Sort, testCasesRequest.Order, testCasesRequest.PageIndex, testCasesRequest.PageSize, testCasesRequest.SuiteName)
	}
	backoff := createBackoff(5 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "GET", "", nil, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

// WriteSavings writes time savings for a step/feature to TI server
func (c *HTTPClient) WriteSavings(ctx context.Context, stepID string, featureName types.SavingsFeature, featureState types.IntelligenceExecutionState, timeTakenMs int64, savingsRequest types.SavingsRequest) error {
	if err := c.validateWriteSavingsArgs(stepID); err != nil {
		return err
	}
	timeTakenMsStr := strconv.Itoa(int(timeTakenMs))
	path := fmt.Sprintf(savingsEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.PipelineID, c.BuildID, c.StageID, stepID, c.Repo, string(featureName), string(featureState), timeTakenMsStr, c.ParentUniqueID)
	_, err := c.do(ctx, c.Endpoint+path, "POST", "", savingsRequest, nil) //nolint:bodyclose
	return err
}

// GetSkipTests submits file checksums to the server and returns files to skip
func (c *HTTPClient) GetSkipTests(ctx context.Context, req v2types.SkipTestsRequest) (types.SkipTestResponse, error) {
	var resp types.SkipTestResponse
	if err := c.validateSubmitChecksumsArgs(req.Files); err != nil {
		return resp, err
	}

	path := c.appendRepoIdentityQuery(fmt.Sprintf(skipTestsEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.Repo, c.ParentUniqueID, coverageEnabled()))
	_, err := c.doWithOptions(ctx, c.Endpoint+path, "POST", c.Sha, req, &resp, true) //nolint:bodyclose
	return resp, err
}

// SelectAndSplit performs test selection and splits tests into balanced partitions for parallel execution
func (c *HTTPClient) SelectAndSplit(ctx context.Context, req v2types.SelectAndSplitRequest) (v2types.SelectAndSplitResponse, error) {
	var resp v2types.SelectAndSplitResponse
	if err := c.validateBasicArgs(); err != nil {
		return resp, err
	}
	path := c.appendRepoIdentityQuery(fmt.Sprintf(selectAndSplitEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.Repo, c.PipelineID, c.BuildID, c.ParentUniqueID, coverageEnabled()))
	backoff := createBackoff(10 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "POST", c.Sha, req, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

// GetStageBatch retrieves the test partition assigned to a specific parallel stage
func (c *HTTPClient) GetStageBatch(ctx context.Context, req v2types.StageBatchRequest) (v2types.StageBatchResponse, error) {
	var resp v2types.StageBatchResponse
	if err := c.validateBasicArgs(); err != nil {
		return resp, err
	}
	path := fmt.Sprintf(stageBatchEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.Repo, c.PipelineID, c.BuildID, c.ParentUniqueID)
	_, err := c.do(ctx, c.Endpoint+path, "POST", c.Sha, req, &resp) //nolint:bodyclose
	return resp, err
}

// GetQuarantinedTests returns a list of quarantined tests for the account and repo
func (c *HTTPClient) GetQuarantinedTests(ctx context.Context) (types.MarkedTestsResponse, error) {
	var resp types.MarkedTestsResponse
	if err := c.validateBasicArgs(); err != nil {
		return resp, err
	}

	path := fmt.Sprintf(quarantinedTestsEndpoint, c.AccountID, c.OrgID, c.ProjectID, c.Repo)
	backoff := createBackoff(5 * 60 * time.Second)
	_, err := c.retry(ctx, c.Endpoint+path, "GET", "", nil, &resp, false, true, backoff) //nolint:bodyclose
	return resp, err
}

// Healthz pings the healthz endpoint
func (c *HTTPClient) Healthz(ctx context.Context) error {
	response, err := c.do(ctx, c.Endpoint+healthzEndpoint, "GET", "", nil, nil)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("TI Healthz Ping failed. Status Code:%s", response.Status)
	}
	return nil
}

// DownloadAgent downloads the agent file from remote storage.
func (c *HTTPClient) DownloadAgent(ctx context.Context, path string) (io.ReadCloser, error) {
	resp, err := c.open(ctx, path, "GET", nil)
	return resp.Body, err
}

func (c *HTTPClient) retry(ctx context.Context, method, path, sha string, in, out interface{}, isOpen, retryOnServerErrors bool, b backoff.BackOff) (*http.Response, error) {
	return c.retryWithOptions(ctx, method, path, sha, in, out, isOpen, retryOnServerErrors, b, false)
}

func (c *HTTPClient) retryWithOptions(ctx context.Context, method, path, sha string, in, out interface{}, isOpen, retryOnServerErrors bool, b backoff.BackOff, gzipBody bool) (*http.Response, error) {
	for {
		var res *http.Response
		var err error
		if !isOpen {
			res, err = c.doWithOptions(ctx, method, path, sha, in, out, gzipBody)
		} else {
			// isOpen sends a raw body (e.g. pre-gzipped UploadITCg). in must be
			// []byte so each attempt gets a fresh reader — a reused io.Reader
			// is exhausted after the first attempt and retries would POST empty.
			payload, ok := in.([]byte)
			if !ok {
				return nil, fmt.Errorf("isOpen retry requires []byte body, got %T", in)
			}
			res, err = c.open(ctx, method, path, bytes.NewReader(payload))
		}

		// do not retry on Canceled or DeadlineExceeded
		if ctxErr := ctx.Err(); ctxErr != nil {
			if isOpen {
				drainAndClose(res)
			}
			return nil, ctxErr
		}

		duration := b.NextBackOff()

		if res != nil {
			// Check the response code. We retry on 5xx-range
			// responses to allow the server time to recover, as
			// 5xx's are typically not permanent errors and may
			// relate to outages on the server side.
			if res.StatusCode >= 500 && retryOnServerErrors {
				if isOpen {
					// open() leaves err=nil on HTTP 5xx; drain/close and
					// return a real error on exhaustion (never nil,nil).
					statusErr := statusError(res)
					drainAndClose(res)
					if duration == backoff.Stop {
						return nil, statusErr
					}
					time.Sleep(duration)
					continue
				}
				// JSON path: doWithOptions already closed the body and set err.
				if duration == backoff.Stop {
					return nil, err
				}
				time.Sleep(duration)
				continue
			}
			if isOpen {
				// isOpen callers (UploadITCg) discard the response; map non-2xx
				// to an error and always drain/close so connections are reused.
				if res.StatusCode >= http.StatusMultipleChoices {
					statusErr := statusError(res)
					drainAndClose(res)
					return nil, statusErr
				}
				drainAndClose(res)
				return nil, nil
			}
		} else if err != nil {
			// Request error: Retry
			if duration == backoff.Stop {
				return nil, err
			}
			time.Sleep(duration)
			continue
		}
		return res, err
	}
}

// drainAndClose discards up to 4KiB of the response body and closes it so the
// underlying connection can be returned to the idle pool.
func drainAndClose(res *http.Response) {
	if res == nil || res.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	_ = res.Body.Close()
}

// statusError builds a client.Error from an HTTP response status. Prefer the
// status text over a nil error so retry exhaustion never reports success.
func statusError(res *http.Response) *Error {
	if res == nil {
		return &Error{Code: 0, Message: "empty response"}
	}
	return &Error{Code: res.StatusCode, Message: http.StatusText(res.StatusCode)}
}

// do is a helper function that posts a signed http request with
// the input encoded and response decoded from json.
func (c *HTTPClient) do(ctx context.Context, path, method, sha string, in, out interface{}) (*http.Response, error) { //nolint:unparam
	return c.doWithOptions(ctx, path, method, sha, in, out, false)
}

func (c *HTTPClient) doWithOptions(ctx context.Context, path, method, sha string, in, out interface{}, gzipBody bool) (*http.Response, error) { //nolint:unparam
	var r io.Reader
	var contentEncoding string

	if in != nil {
		var err error
		r, contentEncoding, err = encodeJSONBody(in, gzipBody)
		if err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, path, r)
	if err != nil {
		return nil, err
	}

	c.setAuthHeader(req)
	// adding sha as request-id for logging context
	if sha != "" {
		req.Header.Add("X-Request-ID", sha)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
		req.Header.Set("Accept-Encoding", "gzip")
	}
	res, err := c.client().Do(req)
	if res != nil {
		defer func() {
			// drain the response body so we can reuse
			// this connection.
			if _, cerr := io.Copy(io.Discard, io.LimitReader(res.Body, 4096)); cerr != nil {
			}
			res.Body.Close()
		}()
	}
	if err != nil {
		return res, err
	}

	// if the response body return no content we exit
	// immediately. We do not read or unmarshal the response
	// and we do not return an error.
	if res.StatusCode == http.StatusNoContent {
		return res, nil
	}

	bodyReader, closeReader, err := responseBodyReader(res.Body, res.Header.Get("Content-Encoding"))
	if err != nil {
		return res, err
	}
	defer closeReader()

	// else read the response body into a byte slice.
	body, err := io.ReadAll(bodyReader)
	if err != nil {
		return res, err
	}

	if res.StatusCode >= http.StatusMultipleChoices {
		// if the response body includes an error message
		// we should return the error string.
		if len(body) != 0 {
			out := new(Error)
			if err := json.Unmarshal(body, out); err == nil {
				return res, &Error{Code: res.StatusCode, Message: out.Message}
			}
			return res, &Error{Code: res.StatusCode, Message: string(body)}
		}
		// if the response body is empty we should return
		// the default status code text.
		return res, errors.New(
			http.StatusText(res.StatusCode),
		)
	}
	if out == nil {
		return res, nil
	}
	return res, json.Unmarshal(body, out)
}

func responseBodyReader(body io.Reader, contentEncoding string) (io.Reader, func() error, error) {
	if !strings.EqualFold(contentEncoding, "gzip") {
		return body, func() error { return nil }, nil
	}

	gz, err := gzip.NewReader(body)
	if err != nil {
		return nil, nil, err
	}

	return gz, gz.Close, nil
}

func encodeJSONBody(in interface{}, gzipBody bool) (io.Reader, string, error) {
	if in == nil {
		return nil, "", nil
	}

	raw := new(bytes.Buffer)
	if err := json.NewEncoder(raw).Encode(in); err != nil {
		return nil, "", err
	}
	if !gzipBody {
		return raw, "", nil
	}

	compressed := new(bytes.Buffer)
	gz := gzip.NewWriter(compressed)
	_, _ = gz.Write(raw.Bytes())
	_ = gz.Close()

	return compressed, "gzip", nil
}

// isPAT reports whether the client token is a Personal Access Token
// (starts with "pat." case-insensitively).
func (c *HTTPClient) isPAT() bool {
	return strings.HasPrefix(strings.ToLower(c.Token), "pat.")
}

// setAuthHeader sets the appropriate auth header on the request.
// PATs use x-api-key; all other tokens use X-Harness-Token.
func (c *HTTPClient) setAuthHeader(req *http.Request) {
	if c.isPAT() {
		req.Header.Set("x-api-key", c.Token)
	} else {
		req.Header.Add("X-Harness-Token", c.Token)
	}
}

// client is a helper function that returns the default client
// if a custom client is not defined.
func (c *HTTPClient) client() *http.Client {
	if c.Client == nil {
		return defaultClient
	}
	return c.Client
}

// helper function to open an http request
func (c *HTTPClient) open(ctx context.Context, path, method string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	c.setAuthHeader(req)
	return c.client().Do(req)
}

func createInfiniteBackoff() *backoff.ExponentialBackOff {
	return createBackoff(0)
}

func createBackoff(maxElapsedTime time.Duration) *backoff.ExponentialBackOff {
	exp := backoff.NewExponentialBackOff()
	exp.MaxElapsedTime = maxElapsedTime
	return exp
}

func (c *HTTPClient) validateTiArgs() error {
	if c.Endpoint == "" {
		return fmt.Errorf("ti endpoint is not set")
	}
	if c.Token == "" {
		return fmt.Errorf("ti token is not set")
	}
	return nil
}

func (c *HTTPClient) validateBasicArgs() error {
	if c.AccountID == "" {
		return fmt.Errorf("accountID is not set")
	}
	if c.OrgID == "" {
		return fmt.Errorf("orgID is not set")
	}
	if c.ProjectID == "" {
		return fmt.Errorf("projectID is not set")
	}
	if c.PipelineID == "" {
		return fmt.Errorf("pipelineID is not set")
	}
	return nil
}

func (c *HTTPClient) validateWriteArgs(stepID, report string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	if err := c.validateBasicArgs(); err != nil {
		return err
	}
	if c.BuildID == "" {
		return fmt.Errorf("buildID is not set")
	}
	if c.StageID == "" {
		return fmt.Errorf("stageID is not set")
	}
	if stepID == "" {
		return fmt.Errorf("stepID is not set")
	}
	if report == "" {
		return fmt.Errorf("report is not set")
	}
	return nil
}

func (c *HTTPClient) validateWriteSavingsArgs(stepID string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	if err := c.validateBasicArgs(); err != nil {
		return err
	}
	if c.BuildID == "" {
		return fmt.Errorf("buildID is not set")
	}
	if c.StageID == "" {
		return fmt.Errorf("stageID is not set")
	}
	if stepID == "" {
		return fmt.Errorf("stepID is not set")
	}
	return nil
}

func (c *HTTPClient) validateDownloadLinkArgs(language string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	if language == "" {
		return fmt.Errorf("language is not set")
	}
	return nil
}

func (c *HTTPClient) validateSelectTestsArgs(stepID, source, target string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	if err := c.validateBasicArgs(); err != nil {
		return err
	}
	if c.BuildID == "" {
		return fmt.Errorf("buildID is not set")
	}
	if c.StageID == "" {
		return fmt.Errorf("stageID is not set")
	}
	if stepID == "" {
		return fmt.Errorf("stepID is not set")
	}
	if source == "" {
		return fmt.Errorf("source branch is not set")
	}
	if target == "" {
		return fmt.Errorf("target branch is not set")
	}
	return nil
}

func (c *HTTPClient) validateUploadCgArgs(stepID, source, target string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	if err := c.validateBasicArgs(); err != nil {
		return err
	}
	if c.BuildID == "" {
		return fmt.Errorf("buildID is not set")
	}
	if c.StageID == "" {
		return fmt.Errorf("stageID is not set")
	}
	if stepID == "" {
		return fmt.Errorf("stepID is not set")
	}
	if source == "" {
		return fmt.Errorf("source branch is not set")
	}
	if target == "" {
		return fmt.Errorf("target branch is not set")
	}
	return nil
}

func (c *HTTPClient) validateGetTestTimesArgs() error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	return c.validateBasicArgs()
}

func (c *HTTPClient) validateCommitInfoArgs(stepID, branch string) error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	if err := c.validateBasicArgs(); err != nil {
		return err
	}
	if c.BuildID == "" {
		return fmt.Errorf("buildID is not set")
	}
	if c.StageID == "" {
		return fmt.Errorf("stageID is not set")
	}
	if stepID == "" {
		return fmt.Errorf("stepID is not set")
	}
	if branch == "" {
		return fmt.Errorf("source branch is not set")
	}
	return nil
}

func (c *HTTPClient) validateMLSelectTestArgs() error {
	if err := c.validateTiArgs(); err != nil {
		return err
	}
	return c.validateBasicArgs()
}

func (c *HTTPClient) validateSubmitChecksumsArgs(checksums map[string]uint64) error {
	if err := c.validateBasicArgs(); err != nil {
		return err
	}
	if len(checksums) == 0 {
		return &Error{Code: 400, Message: "checksums map cannot be empty"}
	}
	for filepath, checksum := range checksums {
		if filepath == "" {
			return &Error{Code: 400, Message: "filepath cannot be empty"}
		}
		if checksum == 0 {
			return &Error{Code: 400, Message: "checksum cannot be zero for file: " + filepath}
		}
	}
	return nil
}

func (c *HTTPClient) SetBasicArguments(summaryRequest *types.SummaryRequest) {
	if summaryRequest.OrgID == "" {
		summaryRequest.OrgID = c.OrgID
	}
	if summaryRequest.ProjectID == "" {
		summaryRequest.ProjectID = c.ProjectID
	}
	if summaryRequest.PipelineID == "" {
		summaryRequest.PipelineID = c.PipelineID
	}
	if summaryRequest.BuildID == "" {
		summaryRequest.BuildID = c.BuildID
	}
	if summaryRequest.ReportType == "" {
		summaryRequest.ReportType = "junit"
	}

	if summaryRequest.AllStages {
		summaryRequest.StageID = ""
		summaryRequest.StepID = ""
	}
}

func (c *HTTPClient) Forward(ctx context.Context, method, path string, body string) (*http.Response, error) {
	url := c.Endpoint + path

	var reqBody io.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}

	return c.open(ctx, url, method, reqBody)
}

// ForwardRetryOptions controls retry behavior for ForwardWithRetry.
//
// Forward (without retry) is used for many paths whose semantics vary —
// some are idempotent reads, some are non-idempotent state mutations.
// Blanket-retrying every Forward call is unsafe. ForwardWithRetry lets the
// caller opt in per call site and tune the policy for that endpoint.
//
// MaxElapsed bounds total time spent retrying (including the initial attempt's
// network time). A zero MaxElapsed disables retry entirely, which is useful
// for unit tests and for codepaths that want explicit "no retry" intent.
//
// RetryOnServerErrors=true retries on 5xx status codes in addition to network
// errors. Safe for idempotent reads (e.g. /v2/stage-batch, /quarantined) and
// for upserts keyed by build-id (e.g. /v2/select-and-split where re-running
// the split for the same build produces the same data).
// Setting it to false retries only on transport-layer errors (TCP RST,
// connection refused, DNS), not on server-returned 5xx — appropriate for
// non-idempotent POSTs where a 500 may have partially applied.
type ForwardRetryOptions struct {
	// MaxElapsed bounds total retry time. Zero disables retries.
	MaxElapsed time.Duration
	// RetryOnServerErrors enables retry on 5xx responses in addition to
	// network-layer errors. Only set to true for idempotent operations.
	RetryOnServerErrors bool
}

// ForwardWithRetry behaves like Forward but transparently retries on transient
// failures (TCP RST, ECONNREFUSED, network blips, optionally 5xx responses)
// using exponential backoff bounded by opts.MaxElapsed.
//
// Use this instead of Forward for high-burst call paths where a small fraction
// of requests will hit transient TCP-layer errors during the request burst —
// e.g. nginx keepalive recycling, load balancer connection draining. The
// retry budget is the caller's choice based on the endpoint's idempotency.
//
// For non-idempotent state mutations, prefer Forward (no retry) or pass
// opts.RetryOnServerErrors=false so only pre-send transport errors retry.
//
// The body string is held verbatim so a fresh io.Reader can be constructed
// on each retry; callers do not need to worry about reader exhaustion.
func (c *HTTPClient) ForwardWithRetry(ctx context.Context, method, path, body string, opts ForwardRetryOptions) (*http.Response, error) {
	url := c.Endpoint + path

	doOnce := func() (*http.Response, error) {
		// Fresh reader per attempt — strings.NewReader is single-shot,
		// so reusing it across retries would silently send an empty body.
		var reqBody io.Reader
		if body != "" {
			reqBody = strings.NewReader(body)
		}
		return c.open(ctx, url, method, reqBody)
	}

	if opts.MaxElapsed <= 0 {
		// Zero MaxElapsed = no retry; behave exactly like Forward.
		return doOnce()
	}

	b := createBackoff(opts.MaxElapsed)
	for {
		res, err := doOnce()

		// Honour context cancellation/deadline immediately.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}

		duration := b.NextBackOff()

		// Retry on 5xx if caller opted in.
		if res != nil && res.StatusCode >= 500 && opts.RetryOnServerErrors {
			statusErr := statusError(res)
			// Drain + close the body so the connection can be reused.
			drainAndClose(res)
			if duration == backoff.Stop {
				// Body already closed — return nil so callers do not try to
				// read a closed Body. Prefer a status-bearing error over nil.
				if statusErr != nil {
					return nil, statusErr
				}
				return nil, err
			}
			time.Sleep(duration)
			continue
		}

		// Retry on transport-layer errors (TCP RST, conn refused, etc.).
		if res == nil && err != nil {
			if duration == backoff.Stop {
				return nil, err
			}
			time.Sleep(duration)
			continue
		}

		// Success or non-retriable response.
		return res, err
	}
}
