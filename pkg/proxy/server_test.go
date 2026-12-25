package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-xray-daemon/pkg/cfg"
	"github.com/stretchr/testify/assert"
)

// Assert that consume returns a ReadSeeker with the same content as the
// ReadCloser passed in.
func TestConsume(t *testing.T) {
	// Create an io.Reader
	r := strings.NewReader("Content")

	// Create an io.ReadCloser
	rc := ioutil.NopCloser(r)

	// Consume ReadCloser and create ReadSeeker
	rs, err := consume(rc)
	assert.Nil(t, err)

	// Read from ReadSeeker
	bytes, err := ioutil.ReadAll(rs)
	assert.Nil(t, err)

	// Assert contents of bytes are same as contents of original Reader
	assert.Equal(t, "Content", string(bytes))
}

// Assert that consume returns a nil ReadSeeker when a nil ReadCloser is passed in
func TestConsumeNilBody(t *testing.T) {
	// Create a nil io.ReadCloser
	var rc io.ReadCloser

	// Consume ReadCloser and create ReadSeeker
	rs, err := consume(rc)
	assert.Nil(t, err)
	assert.Nil(t, rs)
}

// dummyAWSConfig returns an aws.Config with static credentials for tests.
func dummyAWSConfig() aws.Config {
	return aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID:     "id",
				SecretAccessKey: "secret",
				SessionToken:    "token",
			}, nil
		}),
	}
}

// Assert that Director modifies the passed in http.Request
func TestDirector(t *testing.T) {
	// Create proxy server
	s, err := NewServer(cfg.DefaultConfig(), dummyAWSConfig())
	assert.Nil(t, err)

	// Extract director from server
	d := s.Handler.(*operationFilter).proxy.(*httputil.ReverseProxy).Director

	// Create http request to pass to director
	url, err := url.Parse("http://127.0.0.1:2000")
	assert.Nil(t, err)

	header := map[string][]string{
		"Connection": []string{},
	}

	req := &http.Request{
		URL:    url,
		Host:   "127.0.0.1",
		Header: header,
		Body:   ioutil.NopCloser(strings.NewReader("Body")),
	}

	// Apply director to request
	d(req)

	// Assert that the url was changed to point to AWS X-Ray
	assert.Equal(t, "https", req.URL.Scheme)
	assert.Equal(t, "xray.us-east-1.amazonaws.com", req.URL.Host)
	assert.Equal(t, "xray.us-east-1.amazonaws.com", req.Host)

	// Assert that additional headers were added by the signer
	assert.Contains(t, req.Header, "Authorization")
	assert.Contains(t, req.Header, "X-Amz-Security-Token")
	assert.Contains(t, req.Header, "X-Amz-Date")
	assert.NotContains(t, req.Header, "Connection")
}

// Assert that the sampling operations are forwarded to the signing proxy with a
// canonical path.
func TestOperationFilterForwardsSamplingOperations(t *testing.T) {
	for _, tc := range []struct {
		path     string
		expected string
	}{
		{"/GetSamplingRules", "/GetSamplingRules"},
		{"/SamplingTargets", "/SamplingTargets"},
		{"//GetSamplingRules", "/GetSamplingRules"},
		{"/foo/../SamplingTargets", "/SamplingTargets"},
		{"/TraceSegments%2f..%2fGetSamplingRules", "/GetSamplingRules"},
	} {
		forwarded := false
		var forwardedURL *url.URL
		filter := &operationFilter{proxy: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			forwarded = true
			forwardedURL = req.URL
		})}

		rec := httptest.NewRecorder()
		filter.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{}")))

		assert.True(t, forwarded, "expected %v to be forwarded", tc.path)
		assert.Equal(t, tc.expected, forwardedURL.Path)
		assert.Equal(t, tc.expected, forwardedURL.EscapedPath())
	}
}

// Assert that operations other than the sampling operations are rejected without
// being forwarded, so that the daemon's credentials are never lent to them.
func TestOperationFilterRejectsOtherOperations(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/TraceSegments"},           // PutTraceSegments
		{http.MethodPost, "/Traces"},                  // BatchGetTraces
		{http.MethodPost, "/TraceSummaries"},          // GetTraceSummaries
		{http.MethodPost, "/Groups"},                  // GetGroups
		{http.MethodPost, "/CreateGroup"},             // CreateGroup
		{http.MethodPost, "/EncryptionConfig"},        // GetEncryptionConfig
		{http.MethodPost, "/"},                        //
		{http.MethodPost, "/GetSamplingRules/extra"},  // not the operation itself
		{http.MethodPost, "/GetSamplingRules/../Tra"}, // resolves elsewhere
		{http.MethodGet, "/GetSamplingRules"},         // sampling APIs are POST only
		{http.MethodPut, "/SamplingTargets"},
	} {
		filter := &operationFilter{proxy: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			t.Errorf("%v %v was forwarded to the signing proxy", tc.method, tc.path)
		})}

		rec := httptest.NewRecorder()
		filter.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}")))

		assert.Equal(t, http.StatusForbidden, rec.Code, "%v %v", tc.method, tc.path)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.Equal(t, forbiddenBody, rec.Body.String())
	}
}

// Fetching endpoint from aws config instance
func TestEndpoint1(t *testing.T) {
	e := "https://xray.us-east-1.amazonaws.com"
	awsCfg := aws.Config{
		EndpointResolverWithOptions: aws.EndpointResolverWithOptionsFunc(
			func(service, region string, options ...interface{}) (aws.Endpoint, error) {
				return aws.Endpoint{URL: e}, nil
			}),
		Region: "us-west-1",
	}
	// Endpoint value has higher priority than region value
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "Fetching endpoint from config instance")
	assert.Nil(t, err)
}

// Generating endpoint from region value of awsCfg instance
func TestEndpoint2(t *testing.T) {
	e := "https://xray.us-west-1.amazonaws.com"
	awsCfg := aws.Config{
		Region: "us-west-1", // No endpoint
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "Fetching endpoint from region")
	assert.Nil(t, err)
}

// Error received when no endpoint and region value present in awsCfg instance
func TestEndpoint3(t *testing.T) {
	awsCfg := aws.Config{
		// No endpoint and region value
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, "", result, "Endpoint cannot be created")
	assert.NotNil(t, err)
}

func TestEndpoint4(t *testing.T) {
	awsCfg := aws.Config{
		// region value set to ""
		Region: "",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, "", result, "Endpoint cannot be created")
	assert.NotNil(t, err)
}

func TestEndpoint5(t *testing.T) {
	e := "https://xray.us-west-1.amazonaws.com"
	awsCfg := aws.Config{
		Region: "us-west-1", // No endpoint override
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "Endpoint created from region value")
	assert.Nil(t, err)
}

// Testing AWS China partition
func TestEndpoint6(t *testing.T) {
	e := "https://xray.cn-northwest-1.amazonaws.com.cn"
	awsCfg := aws.Config{
		Region: "cn-northwest-1",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "creating endpoint from region")
	assert.Nil(t, err)
}

// Testing AWS China partition
func TestEndpoint7(t *testing.T) {
	e := "https://xray.cn-north-1.amazonaws.com.cn"
	awsCfg := aws.Config{
		Region: "cn-north-1",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "creating endpoint from region")
	assert.Nil(t, err)
}

// Testing AWS Gov partition
func TestEndpoint8(t *testing.T) {
	e := "https://xray.us-gov-east-1.amazonaws.com"
	awsCfg := aws.Config{
		Region: "us-gov-east-1",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "creating endpoint from region")
	assert.Nil(t, err)
}

// Testing AWS Gov partition
func TestEndpoint9(t *testing.T) {
	e := "https://xray.us-gov-west-1.amazonaws.com"
	awsCfg := aws.Config{
		Region: "us-gov-west-1",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "creating endpoint from region")
	assert.Nil(t, err)
}

// Testing ISO region (us-iso)
func TestEndpoint10(t *testing.T) {
	e := "https://xray.us-iso-east-1.c2s.ic.gov"
	awsCfg := aws.Config{
		Region: "us-iso-east-1",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "creating endpoint for ISO region")
	assert.Nil(t, err)
}

// Testing ISO-B region (us-isob)
func TestEndpoint11(t *testing.T) {
	e := "https://xray.us-isob-east-1.sc2s.sgov.gov"
	awsCfg := aws.Config{
		Region: "us-isob-east-1",
	}
	result, err := getServiceEndpoint(&awsCfg)
	assert.Equal(t, e, result, "creating endpoint for ISO-B region")
	assert.Nil(t, err)
}

// A caller that disconnects is logged at debug level, not written to stderr.
func TestProxyErrorLogWriterSilencesCanceledCallers(t *testing.T) {
	var out, debug bytes.Buffer
	w := &proxyErrorLogWriter{
		out:    &out,
		debugf: func(format string, args ...interface{}) { debug.WriteString(fmt.Sprintf(format, args...) + "\n") },
	}

	line := "2021/09/24 22:22:54 http: proxy error: context canceled\n"
	n, err := w.Write([]byte(line))
	assert.Nil(t, err)
	assert.Equal(t, len(line), n)
	assert.Empty(t, out.String())
	assert.Contains(t, debug.String(), "http: proxy error: context canceled")

	// A wrapped error ends with the same standard text and is silenced too.
	_, err = w.Write([]byte("2021/09/24 22:22:54 http: proxy error: Post \"https://xray.us-east-1.amazonaws.com/\": context canceled\n"))
	assert.Nil(t, err)
	assert.Empty(t, out.String())
}

// Other errors keep the default reverse proxy behavior and reach stderr.
func TestProxyErrorLogWriterKeepsOtherErrors(t *testing.T) {
	var out bytes.Buffer
	var debugCalled bool
	w := &proxyErrorLogWriter{
		out:    &out,
		debugf: func(string, ...interface{}) { debugCalled = true },
	}

	line := "2021/09/24 22:22:54 http: proxy error: dial tcp 127.0.0.1:443: connect: connection refused\n"
	_, err := w.Write([]byte(line))
	assert.Nil(t, err)
	assert.Equal(t, line, out.String())
	assert.False(t, debugCalled)
}

// A line that arrives in two writes is filtered once complete.
func TestProxyErrorLogWriterBuffersPartialLines(t *testing.T) {
	var out bytes.Buffer
	w := &proxyErrorLogWriter{out: &out}

	_, err := w.Write([]byte("http: proxy error: some "))
	assert.Nil(t, err)
	assert.Empty(t, out.String())

	_, err = w.Write([]byte("other error\n"))
	assert.Nil(t, err)
	assert.Equal(t, "http: proxy error: some other error\n", out.String())
}

// The reverse proxy filters a canceled request through the ErrorLog set by
// NewServer, and a real transport failure still reaches stderr.
func TestReverseProxyErrorLog(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantEmpty bool
	}{
		{name: "canceled caller", err: context.Canceled, wantEmpty: true},
		{name: "transport failure", err: errors.New("dial tcp: connection refused"), wantEmpty: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			proxy := &httputil.ReverseProxy{
				Director: func(*http.Request) {},
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return nil, tc.err
				}),
				ErrorLog: stdlog.New(&proxyErrorLogWriter{out: &out}, "", 0),
			}

			req := httptest.NewRequest(http.MethodPost, "/GetSamplingRules", nil)
			proxy.ServeHTTP(httptest.NewRecorder(), req)

			if tc.wantEmpty {
				assert.Empty(t, out.String())
			} else {
				assert.Contains(t, out.String(), "http: proxy error:")
				assert.Contains(t, out.String(), "connection refused")
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// NewServer installs the filtering error log on the reverse proxy.
func TestNewServerInstallsFilteringErrorLog(t *testing.T) {
	s, err := NewServer(cfg.DefaultConfig(), dummyAWSConfig())
	assert.Nil(t, err)

	proxy := s.Handler.(*operationFilter).proxy.(*httputil.ReverseProxy)
	_, ok := proxy.ErrorLog.Writer().(*proxyErrorLogWriter)
	assert.True(t, ok, "reverse proxy ErrorLog must use proxyErrorLogWriter")
}
