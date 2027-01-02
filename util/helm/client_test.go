package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	keysync "github.com/argoproj/pkg/v2/sync"
	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/workloadidentity"
	"github.com/argoproj/argo-cd/v3/util/workloadidentity/mocks"
)

type fakeIndexCache struct {
	data []byte
}

type fakeTagsList struct {
	Tags []string `json:"tags"`
}

func (f *fakeIndexCache) SetHelmIndex(_ string, indexData []byte) error {
	f.data = indexData
	return nil
}

func (f *fakeIndexCache) GetHelmIndex(_ string, indexData *[]byte) error {
	*indexData = f.data
	return nil
}

func TestIndex(t *testing.T) {
	t.Run("Invalid", func(t *testing.T) {
		client := NewClient("", HelmCreds{}, false, "", "")
		_, err := client.GetIndex(t.Context(), false, 10000)
		require.Error(t, err)
	})
	t.Run("Stable", func(t *testing.T) {
		client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{}, false, "", "")
		index, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)
		assert.NotNil(t, index)
	})
	t.Run("BasicAuth", func(t *testing.T) {
		client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{
			Username: "my-password",
			Password: "my-username",
		}, false, "", "")
		index, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)
		assert.NotNil(t, index)
	})

	t.Run("Cached", func(t *testing.T) {
		fakeIndex := Index{Entries: map[string]Entries{"fake": {}}}
		data := bytes.Buffer{}
		err := yaml.NewEncoder(&data).Encode(fakeIndex)
		require.NoError(t, err)

		client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{}, false, "", "", WithIndexCache(&fakeIndexCache{data: data.Bytes()}))
		index, err := client.GetIndex(t.Context(), false, 10000)

		require.NoError(t, err)
		assert.Equal(t, fakeIndex, *index)
	})

	t.Run("Limited", func(t *testing.T) {
		client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{}, false, "", "")
		_, err := client.GetIndex(t.Context(), false, 100)

		assert.ErrorContains(t, err, "unexpected end of stream")
	})
}

func Test_nativeHelmChart_ExtractChart(t *testing.T) {
	client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{}, false, "", "")
	path, closer, err := client.ExtractChart(t.Context(), "argo-cd", "0.7.1", false, math.MaxInt64, true)
	require.NoError(t, err)
	defer utilio.Close(closer)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

func Test_nativeHelmChart_ExtractChartWithLimiter(t *testing.T) {
	client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{}, false, "", "")
	_, _, err := client.ExtractChart(t.Context(), "argo-cd", "0.7.1", false, 100, false)
	require.Error(t, err, "error while iterating on tar reader: unexpected EOF")
}

func Test_nativeHelmChart_ExtractChart_insecure(t *testing.T) {
	client := NewClient("https://argoproj.github.io/argo-helm", HelmCreds{InsecureSkipVerify: true}, false, "", "")
	path, closer, err := client.ExtractChart(t.Context(), "argo-cd", "0.7.1", false, math.MaxInt64, true)
	require.NoError(t, err)
	defer utilio.Close(closer)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

func Test_normalizeChartName(t *testing.T) {
	t.Run("Test non-slashed name", func(t *testing.T) {
		n := normalizeChartName("mychart")
		assert.Equal(t, "mychart", n)
	})
	t.Run("Test single-slashed name", func(t *testing.T) {
		n := normalizeChartName("myorg/mychart")
		assert.Equal(t, "mychart", n)
	})
	t.Run("Test chart name with suborg", func(t *testing.T) {
		n := normalizeChartName("myorg/mysuborg/mychart")
		assert.Equal(t, "mychart", n)
	})
	t.Run("Test double-slashed name", func(t *testing.T) {
		n := normalizeChartName("myorg//mychart")
		assert.Equal(t, "mychart", n)
	})
	t.Run("Test invalid chart name - ends with slash", func(t *testing.T) {
		n := normalizeChartName("myorg/")
		assert.Equal(t, "myorg/", n)
	})
	t.Run("Test invalid chart name - is dot", func(t *testing.T) {
		n := normalizeChartName("myorg/.")
		assert.Equal(t, "myorg/.", n)
	})
	t.Run("Test invalid chart name - is two dots", func(t *testing.T) {
		n := normalizeChartName("myorg/..")
		assert.Equal(t, "myorg/..", n)
	})
}

func TestIsHelmOciRepo(t *testing.T) {
	tests := []struct {
		name    string
		repoURL string
		want    bool
	}{
		{name: "hostname", repoURL: "demo.goharbor.io", want: true},
		{name: "hostname with port", repoURL: "demo.goharbor.io:8080", want: true},
		{name: "hostname with path", repoURL: "demo.goharbor.io/library", want: true},
		{name: "IPv4", repoURL: "192.168.100.150", want: true},
		{name: "IPv4 with port", repoURL: "192.168.100.150:1843", want: true},
		{name: "IPv4 with port and path", repoURL: "192.168.100.150:1843/library", want: true},
		{name: "IPv6 with port", repoURL: "[::1]:5000", want: true},
		{name: "empty", repoURL: "", want: false},
		{name: "https hostname", repoURL: "https://demo.goharbor.io", want: false},
		{name: "https hostname with port", repoURL: "https://demo.goharbor.io:8080", want: false},
		{name: "https hostname with path", repoURL: "https://demo.goharbor.io/library", want: false},
		{name: "https IPv4 with port", repoURL: "https://192.168.100.150:1843", want: false},
		{name: "oci IPv4 with port", repoURL: "oci://192.168.100.150:1843", want: false},
		// Unlikely inputs in practice; they document the boundary of what the check rejects.
		{name: "non-numeric port", repoURL: "demo.goharbor.io:abc", want: false},
		{name: "whitespace", repoURL: "demo.goharbor.io ", want: false},
		{name: "fragment", repoURL: "demo.goharbor.io#latest", want: false},
		{name: "path without host", repoURL: "/192.168.100.150:1843", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsHelmOciRepo(tt.repoURL))
		})
	}
}

func TestGetIndexURL(t *testing.T) {
	urlTemplate := `https://gitlab.com/projects/%s/packages/helm/stable`
	t.Run("URL without escaped characters", func(t *testing.T) {
		rawURL := fmt.Sprintf(urlTemplate, "232323982")
		want := rawURL + "/index.yaml"
		got, err := getIndexURL(rawURL)
		assert.Equal(t, want, got)
		require.NoError(t, err)
	})
	t.Run("URL with escaped characters", func(t *testing.T) {
		rawURL := fmt.Sprintf(urlTemplate, "mygroup%2Fmyproject")
		want := rawURL + "/index.yaml"
		got, err := getIndexURL(rawURL)
		assert.Equal(t, want, got)
		require.NoError(t, err)
	})
	t.Run("URL with invalid escaped characters", func(t *testing.T) {
		rawURL := fmt.Sprintf(urlTemplate, "mygroup%**myproject")
		got, err := getIndexURL(rawURL)
		assert.Empty(t, got)
		require.Error(t, err)
	})
}

func TestGetTagsFromUrl(t *testing.T) {
	t.Run("should return tags correctly while following the link header", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Logf("called %s", r.URL.Path)
			var responseTags fakeTagsList
			w.Header().Set("Content-Type", "application/json")
			if !strings.Contains(r.URL.String(), "token") {
				w.Header().Set("Link", fmt.Sprintf("<https://%s%s?token=next-token>; rel=next", r.Host, r.URL.Path))
				responseTags = fakeTagsList{
					Tags: []string{"first"},
				}
			} else {
				responseTags = fakeTagsList{
					Tags: []string{
						"second",
						"2.8.0",
						"2.8.0-prerelease",
						"2.8.0_build",
						"2.8.0-prerelease_build",
						"2.8.0-prerelease.1_build.1234",
					},
				}
			}
			w.WriteHeader(http.StatusOK)
			require.NoError(t, json.NewEncoder(w).Encode(responseTags))
		}))

		client := NewClient(server.URL, HelmCreds{InsecureSkipVerify: true}, true, "", "")

		tags, err := client.GetTags(t.Context(), "mychart", true)
		require.NoError(t, err)
		assert.ElementsMatch(t, tags, []string{
			"first",
			"second",
			"2.8.0",
			"2.8.0-prerelease",
			"2.8.0+build",
			"2.8.0-prerelease+build",
			"2.8.0-prerelease.1+build.1234",
		})
	})

	t.Run("should return an error not when oci is not enabled", func(t *testing.T) {
		client := NewClient("example.com", HelmCreds{}, false, "", "")

		_, err := client.GetTags(t.Context(), "my-chart", true)
		assert.ErrorIs(t, ErrOCINotEnabled, err)
	})
}

func TestGetTagsFromURLPrivateRepoAuthentication(t *testing.T) {
	username := "my-username"
	password := "my-password"
	expectedAuthorization := "Basic bXktdXNlcm5hbWU6bXktcGFzc3dvcmQ=" // base64(user:password)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Logf("called %s", r.URL.Path)

		authorization := r.Header.Get("Authorization")

		if authorization == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="helm repo to get tags"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		assert.Equal(t, expectedAuthorization, authorization)

		responseTags := fakeTagsList{
			Tags: []string{
				"2.8.0",
				"2.8.0-prerelease",
				"2.8.0_build",
				"2.8.0-prerelease_build",
				"2.8.0-prerelease.1_build.1234",
			},
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(w).Encode(responseTags))
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	testCases := []struct {
		name    string
		repoURL string
	}{
		{
			name:    "should login correctly when the repo path is in the server root with http scheme",
			repoURL: server.URL,
		},
		{
			name:    "should login correctly when the repo path is not in the server root with http scheme",
			repoURL: server.URL + "/my-repo",
		},
		{
			name:    "should login correctly when the repo path is in the server root without http scheme",
			repoURL: serverURL.Host,
		},
		{
			name:    "should login correctly when the repo path is not in the server root without http scheme",
			repoURL: serverURL.Host + "/my-repo",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			client := NewClient(testCase.repoURL, HelmCreds{
				InsecureSkipVerify: true,
				Username:           username,
				Password:           password,
			}, true, "", "")

			tags, err := client.GetTags(t.Context(), "mychart", true)

			require.NoError(t, err)
			assert.ElementsMatch(t, tags, []string{
				"2.8.0",
				"2.8.0-prerelease",
				"2.8.0+build",
				"2.8.0-prerelease+build",
				"2.8.0-prerelease.1+build.1234",
			})
		})
	}
}

func TestGetTagsFromURLPrivateRepoWithAzureWorkloadIdentityAuthentication(t *testing.T) {
	expectedAuthorization := "Basic MDAwMDAwMDAtMDAwMC0wMDAwLTAwMDAtMDAwMDAwMDAwMDAwOmFjY2Vzc1Rva2Vu" // base64(00000000-0000-0000-0000-000000000000:accessToken)
	mockServerURL := ""
	mockedServerURL := func() string {
		return mockServerURL
	}

	workloadIdentityMock := &mocks.TokenProvider{}
	workloadIdentityMock.EXPECT().GetToken("https://management.core.windows.net/.default").Return(&workloadidentity.Token{AccessToken: "accessToken"}, nil)

	mockServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Logf("called %s", r.URL.Path)

		switch r.URL.Path {
		case "/v2/":
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm=%q,service=%q`, mockedServerURL(), mockedServerURL()[8:]))
			w.WriteHeader(http.StatusUnauthorized)

		case "/oauth2/exchange":
			response := `{"refresh_token":"accessToken"}`
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte(response))
			require.NoError(t, err)
		default:
			authorization := r.Header.Get("Authorization")

			if authorization == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="helm repo to get tags"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			assert.Equal(t, expectedAuthorization, authorization)

			responseTags := fakeTagsList{
				Tags: []string{
					"2.8.0",
					"2.8.0-prerelease",
					"2.8.0_build",
					"2.8.0-prerelease_build",
					"2.8.0-prerelease.1_build.1234",
				},
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			require.NoError(t, json.NewEncoder(w).Encode(responseTags))
		}
	}))
	mockServerURL = mockServer.URL
	t.Cleanup(mockServer.Close)

	serverURL, err := url.Parse(mockServer.URL)
	require.NoError(t, err)

	testCases := []struct {
		name    string
		repoURL string
	}{
		{
			name:    "should login correctly when the repo path is in the server root with http scheme",
			repoURL: mockServer.URL,
		},
		{
			name:    "should login correctly when the repo path is not in the server root with http scheme",
			repoURL: mockServer.URL + "/my-repo",
		},
		{
			name:    "should login correctly when the repo path is in the server root without http scheme",
			repoURL: serverURL.Host,
		},
		{
			name:    "should login correctly when the repo path is not in the server root without http scheme",
			repoURL: serverURL.Host + "/my-repo",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			client := NewClient(testCase.repoURL, AzureWorkloadIdentityCreds{
				repoURL:            mockServer.URL[8:],
				InsecureSkipVerify: true,
				tokenProvider:      workloadIdentityMock,
			}, true, "", "")

			tags, err := client.GetTags(t.Context(), "mychart", true)

			require.NoError(t, err)
			assert.ElementsMatch(t, tags, []string{
				"2.8.0",
				"2.8.0-prerelease",
				"2.8.0+build",
				"2.8.0-prerelease+build",
				"2.8.0-prerelease.1+build.1234",
			})
		})
	}
}

func TestGetTagsFromURLEnvironmentAuthentication(t *testing.T) {
	bearerToken := "Zm9vOmJhcg=="
	expectedAuthorization := "Basic " + bearerToken
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Logf("called %s", r.URL.Path)

		authorization := r.Header.Get("Authorization")
		if authorization == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="helm repo to get tags"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		assert.Equal(t, expectedAuthorization, authorization)

		responseTags := fakeTagsList{
			Tags: []string{
				"2.8.0",
				"2.8.0-prerelease",
				"2.8.0_build",
				"2.8.0-prerelease_build",
				"2.8.0-prerelease.1_build.1234",
			},
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(w).Encode(responseTags))
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	t.Setenv("DOCKER_CONFIG", tempDir)

	config := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, server.URL, bearerToken)
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o666))

	testCases := []struct {
		name    string
		repoURL string
	}{
		{
			name:    "should login correctly when the repo path is in the server root with http scheme",
			repoURL: server.URL,
		},
		{
			name:    "should login correctly when the repo path is not in the server root with http scheme",
			repoURL: server.URL + "/my-repo",
		},
		{
			name:    "should login correctly when the repo path is in the server root without http scheme",
			repoURL: serverURL.Host,
		},
		{
			name:    "should login correctly when the repo path is not in the server root without http scheme",
			repoURL: serverURL.Host + "/my-repo",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			client := NewClient(testCase.repoURL, HelmCreds{
				InsecureSkipVerify: true,
			}, true, "", "")

			tags, err := client.GetTags(t.Context(), "mychart", true)

			require.NoError(t, err)
			assert.ElementsMatch(t, tags, []string{
				"2.8.0",
				"2.8.0-prerelease",
				"2.8.0+build",
				"2.8.0-prerelease+build",
				"2.8.0-prerelease.1+build.1234",
			})
		})
	}
}

func TestGetTagsCaching(t *testing.T) {
	requestCount := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		t.Logf("request %d called %s", requestCount, r.URL.Path)

		responseTags := fakeTagsList{
			Tags: []string{
				"1.0.0",
				"1.1.0",
				"2.0.0_beta",
			},
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(w).Encode(responseTags))
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	t.Run("should cache tags correctly", func(t *testing.T) {
		cache := &fakeIndexCache{}
		client := NewClient(serverURL.Host, HelmCreds{
			InsecureSkipVerify: true,
		}, true, "", "", WithIndexCache(cache))

		tags1, err := client.GetTags(t.Context(), "mychart", false)
		require.NoError(t, err)
		assert.ElementsMatch(t, tags1, []string{
			"1.0.0",
			"1.1.0",
			"2.0.0+beta",
		})
		assert.Equal(t, 1, requestCount)

		requestCount = 0

		tags2, err := client.GetTags(t.Context(), "mychart", false)
		require.NoError(t, err)
		assert.ElementsMatch(t, tags2, []string{
			"1.0.0",
			"1.1.0",
			"2.0.0+beta",
		})
		assert.Equal(t, 0, requestCount)

		assert.NotEmpty(t, cache.data)

		type entriesStruct struct {
			Tags []string
		}
		var entries entriesStruct
		err = json.Unmarshal(cache.data, &entries)
		require.NoError(t, err)
		assert.ElementsMatch(t, entries.Tags, []string{
			"1.0.0",
			"1.1.0",
			"2.0.0+beta",
		})
	})

	t.Run("should bypass cache when noCache is true", func(t *testing.T) {
		cache := &fakeIndexCache{}
		client := NewClient(serverURL.Host, HelmCreds{
			InsecureSkipVerify: true,
		}, true, "", "", WithIndexCache(cache))

		requestCount = 0

		tags1, err := client.GetTags(t.Context(), "mychart", true)
		require.NoError(t, err)
		assert.ElementsMatch(t, tags1, []string{
			"1.0.0",
			"1.1.0",
			"2.0.0+beta",
		})
		assert.Equal(t, 1, requestCount)

		tags2, err := client.GetTags(t.Context(), "mychart", true)
		require.NoError(t, err)
		assert.ElementsMatch(t, tags2, []string{
			"1.0.0",
			"1.1.0",
			"2.0.0+beta",
		})
		assert.Equal(t, 2, requestCount)
	})
}

func TestGetTagsUsesHTTP2(t *testing.T) {
	t.Run("should negotiate HTTP/2 when TLS is configured", func(t *testing.T) {
		var requestProtos []string
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestProtos = append(requestProtos, r.Proto)
			t.Logf("called %s with proto %s", r.URL.Path, r.Proto)

			responseTags := fakeTagsList{
				Tags: []string{"1.0.0"},
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			require.NoError(t, json.NewEncoder(w).Encode(responseTags))
		}))
		// httptest.NewTLSServer only advertises http/1.1 in ALPN, so we must
		// configure the server to also offer h2 for HTTP/2 negotiation to work.
		server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
		server.StartTLS()
		t.Cleanup(server.Close)

		client := NewClient(server.URL, HelmCreds{InsecureSkipVerify: true}, true, "", "")

		tags, err := client.GetTags(t.Context(), "mychart", true)
		require.NoError(t, err)
		assert.Equal(t, []string{"1.0.0"}, tags)

		// Verify that at least one request used HTTP/2. When ForceAttemptHTTP2 is
		// not set on the Transport, Go's TLS stack won't negotiate h2 even though
		// the server supports it, because a custom TLSClientConfig disables the
		// automatic HTTP/2 setup.
		require.NotEmpty(t, requestProtos, "expected at least one request to the server")
		hasHTTP2 := slices.Contains(requestProtos, "HTTP/2.0")
		assert.True(t, hasHTTP2, "expected at least one HTTP/2 request, but got protocols: %v", requestProtos)
	})
}

func TestLoadRepoIndexUsesHTTP2(t *testing.T) {
	t.Run("should negotiate HTTP/2 when fetching index", func(t *testing.T) {
		var requestProto string
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestProto = r.Proto
			t.Logf("called %s with proto %s", r.URL.Path, r.Proto)

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`apiVersion: v1
entries: {}
`))
		}))
		server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
		server.StartTLS()
		t.Cleanup(server.Close)

		client := NewClient(server.URL, HelmCreds{InsecureSkipVerify: true}, false, "", "")

		_, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)

		assert.Equal(t, "HTTP/2.0", requestProto, "expected HTTP/2 request for index fetch, but got %s", requestProto)
	})
}

func TestUserAgentIsSet(t *testing.T) {
	t.Run("Default User-Agent for traditional Helm repo", func(t *testing.T) {
		// Create a test server that captures the User-Agent header
		receivedUserAgent := ""
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			receivedUserAgent = r.Header.Get("User-Agent")

			// Return a valid minimal index.yaml
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`apiVersion: v1
entries: {}
`))
		}))
		defer ts.Close()

		// Create client and make a request
		client := NewClient(ts.URL, HelmCreds{}, false, "", "")
		_, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)

		// Verify User-Agent was set and contains expected components
		assert.NotEmpty(t, receivedUserAgent, "User-Agent header should be set")
		assert.Contains(t, receivedUserAgent, "argocd-repo-server", "User-Agent should contain 'argocd-repo-server'")
		t.Logf("User-Agent sent: %s", receivedUserAgent)
	})

	t.Run("Custom User-Agent via WithUserAgent option", func(t *testing.T) {
		// Create a test server that captures the User-Agent header
		receivedUserAgent := ""
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			receivedUserAgent = r.Header.Get("User-Agent")

			// Return a valid minimal index.yaml
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`apiVersion: v1
entries: {}
`))
		}))
		defer ts.Close()

		// Create client with custom User-Agent
		customUA := "my-custom-app/1.2.3 (contact@example.com)"
		client := NewClient(ts.URL, HelmCreds{}, false, "", "", WithUserAgent(customUA))
		_, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)

		// Verify custom User-Agent was used
		assert.Equal(t, customUA, receivedUserAgent, "Custom User-Agent should be used")
		t.Logf("Custom User-Agent sent: %s", receivedUserAgent)
	})
}

func TestUserAgentRequiredByServer(t *testing.T) {
	t.Run("Server rejects requests without User-Agent", func(t *testing.T) {
		// Create a test server that mimics Wikimedia's behavior
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userAgent := r.Header.Get("User-Agent")

			t.Logf("Server received User-Agent: '%s'", userAgent)

			if userAgent == "" {
				// Mimic Wikimedia's rejection of empty User-Agent
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`authorization failed: Please set a user-agent and respect our robot policy`))
				return
			}

			// Accept request with User-Agent
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`apiVersion: v1
entries: {}
`))
		}))
		defer ts.Close()

		// Create client (should automatically set User-Agent)
		client := NewClient(ts.URL, HelmCreds{}, false, "", "")
		_, err := client.GetIndex(t.Context(), false, 10000)

		// Should succeed because our implementation sets User-Agent
		require.NoError(t, err, "Request should succeed with User-Agent set")
		t.Log("Success! Server accepted request with User-Agent")
	})
}

func TestUserAgentPriority(t *testing.T) {
	t.Run("Custom User-Agent set via WithUserAgent option", func(t *testing.T) {
		// Create a test server that captures the User-Agent header
		receivedUserAgent := ""
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			receivedUserAgent = r.Header.Get("User-Agent")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`apiVersion: v1
entries: {}
`))
		}))
		defer ts.Close()

		// Set custom User-Agent using WithUserAgent option
		customUA := "CustomAgent/1.0 (test)"
		client := NewClient(ts.URL, HelmCreds{}, false, "", "", WithUserAgent(customUA))
		_, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)

		// Verify custom User-Agent was used
		assert.Equal(t, customUA, receivedUserAgent, "Custom User-Agent should be used when set")
		t.Logf("Custom User-Agent sent: %s", receivedUserAgent)
	})

	t.Run("Default User-Agent used when no custom value provided", func(t *testing.T) {
		// Create a test server that captures the User-Agent header
		receivedUserAgent := ""
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			receivedUserAgent = r.Header.Get("User-Agent")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`apiVersion: v1
entries: {}
`))
		}))
		defer ts.Close()

		// Create client without custom User-Agent
		client := NewClient(ts.URL, HelmCreds{}, false, "", "")
		_, err := client.GetIndex(t.Context(), false, 10000)
		require.NoError(t, err)

		// Verify default User-Agent was used
		assert.Contains(t, receivedUserAgent, "argocd-repo-server", "Should use default User-Agent format")
		t.Logf("Default User-Agent sent: %s", receivedUserAgent)
	})
}

func TestWithPlainHTTP(t *testing.T) {
	t.Run("not set by default", func(t *testing.T) {
		c := NewClient("my.registry.com", HelmCreds{}, true, "", "")
		assert.False(t, c.(*nativeHelmChart).plainHTTP)
	})

	t.Run("set via WithPlainHTTP option", func(t *testing.T) {
		c := NewClient("my.registry.com", HelmCreds{}, true, "", "", WithPlainHTTP())
		assert.True(t, c.(*nativeHelmChart).plainHTTP)
	})
}

func Test_nativeHelmChart_ExtractChartRespectsChartCacheExpiration(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)

	var (
		mu            sync.Mutex
		chartRequests int
		chartArchive  = testHelmChartArchive(t, chartName, chartVersion, "foo: first\n")
		server        *httptest.Server
	)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = fmt.Fprintf(w, `apiVersion: v1
entries:
  %[1]s:
  - apiVersion: v2
    name: %[1]s
    version: %[2]s
    urls:
    - %[3]s/%[1]s-%[2]s.tgz
`, chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			mu.Lock()
			chartRequests++
			body := append([]byte(nil), chartArchive...)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, HelmCreds{}, false, "", "",
		WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())),
		WithHelmChartCacheExpiration(time.Hour),
	)
	nativeClient, ok := client.(*nativeHelmChart)
	require.True(t, ok)

	extractValues := func() string {
		t.Helper()
		path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
		require.NoError(t, err)
		defer utilio.Close(closer)

		values, err := os.ReadFile(filepath.Join(path, "values.yaml"))
		require.NoError(t, err)
		return string(values)
	}
	requireChartRequests := func(expected int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, expected, chartRequests)
	}

	require.Equal(t, "foo: first\n", extractValues())
	requireChartRequests(1)

	secondChartArchive := testHelmChartArchive(t, chartName, chartVersion, "foo: second\n")
	mu.Lock()
	chartArchive = secondChartArchive
	mu.Unlock()

	require.Equal(t, "foo: first\n", extractValues())
	requireChartRequests(1)

	cachedChartPath, err := nativeClient.getCachedChartPath(chartName, chartVersion)
	require.NoError(t, err)
	expired := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(cachedChartPath, expired, expired))

	require.Equal(t, "foo: second\n", extractValues())
	requireChartRequests(2)
}

func Test_nativeHelmChart_ExtractChartEvictsUnextractableCachedArchive(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)

	var (
		mu            sync.Mutex
		chartRequests int
		// The repository first serves an empty archive, as it can during a brief outage:
		// helm pull exits 0 for it when the index entry has no digest.
		chartArchive []byte
		server       *httptest.Server
	)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = fmt.Fprintf(w, `apiVersion: v1
entries:
  %[1]s:
  - apiVersion: v2
    name: %[1]s
    version: %[2]s
    urls:
    - %[3]s/%[1]s-%[2]s.tgz
`, chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			mu.Lock()
			chartRequests++
			body := append([]byte(nil), chartArchive...)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, HelmCreds{}, false, "", "",
		WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())),
		WithHelmChartCacheExpiration(24*time.Hour),
	)

	_, _, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.ErrorContains(t, err, "error untarring chart")

	// The repository recovers and serves a valid archive. The empty archive must not be
	// served from the cache until it expires: the next call downloads the chart again.
	mu.Lock()
	chartArchive = testHelmChartArchive(t, chartName, chartVersion, "foo: recovered\n")
	mu.Unlock()

	path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.NoError(t, err)
	defer utilio.Close(closer)

	values, err := os.ReadFile(filepath.Join(path, "values.yaml"))
	require.NoError(t, err)
	require.Equal(t, "foo: recovered\n", string(values))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, chartRequests)
}

func Test_nativeHelmChart_ExtractChartKeepsCachedArchiveOnCancelledContext(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)

	var (
		mu            sync.Mutex
		chartRequests int
		server        *httptest.Server
	)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = fmt.Fprintf(w, `apiVersion: v1
entries:
  %[1]s:
  - apiVersion: v2
    name: %[1]s
    version: %[2]s
    urls:
    - %[3]s/%[1]s-%[2]s.tgz
`, chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			mu.Lock()
			chartRequests++
			mu.Unlock()

			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(testHelmChartArchive(t, chartName, chartVersion, "foo: cached\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, HelmCreds{}, false, "", "",
		WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())),
		WithHelmChartCacheExpiration(24*time.Hour),
	)

	// Populate the cache with a valid archive. The size limit is disabled so
	// extraction goes through exec.CommandContext, which a cancelled context
	// fails even for a valid archive.
	_, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, true)
	require.NoError(t, err)
	utilio.Close(closer)

	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = client.ExtractChart(cancelledCtx, chartName, chartVersion, false, math.MaxInt64, true)
	require.ErrorContains(t, err, "error untarring chart")

	// Cancellation is not evidence the archive is unusable: the next live
	// request reuses the cached chart instead of downloading it again.
	path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, true)
	require.NoError(t, err)
	defer utilio.Close(closer)

	values, err := os.ReadFile(filepath.Join(path, "values.yaml"))
	require.NoError(t, err)
	require.Equal(t, "foo: cached\n", string(values))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, chartRequests)
}

func Test_nativeHelmChart_ExtractChartKeepsCachedArchiveWhenSizeLimitExceeded(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)

	var (
		mu            sync.Mutex
		chartRequests int
		server        *httptest.Server
	)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = fmt.Fprintf(w, `apiVersion: v1
entries:
  %[1]s:
  - apiVersion: v2
    name: %[1]s
    version: %[2]s
    urls:
    - %[3]s/%[1]s-%[2]s.tgz
`, chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			mu.Lock()
			chartRequests++
			mu.Unlock()

			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(testHelmChartArchive(t, chartName, chartVersion, "foo: cached\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, HelmCreds{}, false, "", "",
		WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())),
		WithHelmChartCacheExpiration(24*time.Hour),
	)

	_, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.NoError(t, err)
	utilio.Close(closer)

	// A specifically large chart hitting the extracted-size limit is not a
	// corrupt archive: it must stay cached instead of being deleted and
	// re-downloaded on every refresh.
	_, _, err = client.ExtractChart(t.Context(), chartName, chartVersion, false, 1, false)
	require.ErrorContains(t, err, "error untarring chart")

	path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.NoError(t, err)
	defer utilio.Close(closer)

	values, err := os.ReadFile(filepath.Join(path, "values.yaml"))
	require.NoError(t, err)
	require.Equal(t, "foo: cached\n", string(values))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, chartRequests)
}

func Test_nativeHelmChart_ExtractChartCachesFirstDownloadWhenSizeLimitExceeded(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)

	var (
		mu            sync.Mutex
		chartRequests int
		server        *httptest.Server
	)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = fmt.Fprintf(w, `apiVersion: v1
entries:
  %[1]s:
  - apiVersion: v2
    name: %[1]s
    version: %[2]s
    urls:
    - %[3]s/%[1]s-%[2]s.tgz
`, chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			mu.Lock()
			chartRequests++
			mu.Unlock()

			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(testHelmChartArchive(t, chartName, chartVersion, "foo: cached\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, HelmCreds{}, false, "", "",
		WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())),
		WithHelmChartCacheExpiration(24*time.Hour),
	)

	// The chart is over the extracted-size limit from the very first
	// download, so validation stops at the same budget and is inconclusive
	// rather than invalid. It must still be cached: repeated calls fail on
	// the limit without downloading the chart again.
	for range 3 {
		_, _, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, 1, false)
		require.ErrorContains(t, err, "error untarring chart")
	}

	path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.NoError(t, err)
	defer utilio.Close(closer)

	values, err := os.ReadFile(filepath.Join(path, "values.yaml"))
	require.NoError(t, err)
	require.Equal(t, "foo: cached\n", string(values))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, chartRequests)
}

func Test_nativeHelmChart_ExtractChartEvictsCorruptAlreadyCachedArchive(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)

	var (
		mu            sync.Mutex
		chartRequests int
		server        *httptest.Server
	)

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			w.Header().Set("Content-Type", "application/x-yaml")
			_, _ = fmt.Fprintf(w, `apiVersion: v1
entries:
  %[1]s:
  - apiVersion: v2
    name: %[1]s
    version: %[2]s
    urls:
    - %[3]s/%[1]s-%[2]s.tgz
`, chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			mu.Lock()
			chartRequests++
			mu.Unlock()

			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(testHelmChartArchive(t, chartName, chartVersion, "foo: recovered\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := NewClient(server.URL, HelmCreds{}, false, "", "",
		WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())),
		WithHelmChartCacheExpiration(24*time.Hour),
	)
	nativeClient, ok := client.(*nativeHelmChart)
	require.True(t, ok)

	_, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.NoError(t, err)
	utilio.Close(closer)

	// Simulate an archive cached by an older version before downloads were
	// validated: the cached file holds non-gzip bytes (an empty file would
	// extract successfully under bsdtar). The size limit is disabled so
	// extraction goes through GNU tar, whose errors do not say whether the
	// archive itself is corrupt.
	cachedChartPath, err := nativeClient.getCachedChartPath(chartName, chartVersion)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachedChartPath, []byte("<html>not a chart</html>"), 0o644))

	_, _, err = client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, true)
	require.ErrorContains(t, err, "error untarring chart")

	// The corrupt archive was evicted, so the next call downloads it again.
	path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
	require.NoError(t, err)
	defer utilio.Close(closer)

	values, err := os.ReadFile(filepath.Join(path, "values.yaml"))
	require.NoError(t, err)
	require.Equal(t, "foo: recovered\n", string(values))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, chartRequests)
}

func Test_checkChartArchive(t *testing.T) {
	validPath := filepath.Join(t.TempDir(), "valid.tgz")
	require.NoError(t, os.WriteFile(validPath, testHelmChartArchive(t, "test-chart", "1.0.0", strings.Repeat("x", 4096)), 0o644))
	corruptPath := filepath.Join(t.TempDir(), "corrupt.tgz")
	require.NoError(t, os.WriteFile(corruptPath, []byte("not gzip"), 0o644))

	require.Equal(t, chartArchiveValid, checkChartArchive(t.Context(), validPath, math.MaxInt64))
	require.Equal(t, chartArchiveValid, checkChartArchive(t.Context(), validPath, 0))
	// Over the validation budget is inconclusive, not corruption, so a valid
	// chart larger than the extracted-size limit is never evicted for it.
	require.Equal(t, chartArchiveInconclusive, checkChartArchive(t.Context(), validPath, 1))
	// A budget one byte short of a tar header must stay inconclusive: the
	// header read fills its buffer, which can discard the budget error.
	require.Equal(t, chartArchiveInconclusive, checkChartArchive(t.Context(), validPath, 511))
	require.Equal(t, chartArchiveInconclusive, checkChartArchive(t.Context(), filepath.Join(t.TempDir(), "missing.tgz"), 0))
	require.Equal(t, chartArchiveInvalid, checkChartArchive(t.Context(), corruptPath, math.MaxInt64))

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, chartArchiveInconclusive, checkChartArchive(cancelled, validPath, 0))

	// An archive extraction rejects for an escaping symlink must not
	// validate as cacheable, or the rejection is served from cache after
	// the repository replaces it with a fixed archive.
	unsafePath := filepath.Join(t.TempDir(), "unsafe.tgz")
	var unsafeBuf bytes.Buffer
	unsafeGz := gzip.NewWriter(&unsafeBuf)
	unsafeTw := tar.NewWriter(unsafeGz)
	require.NoError(t, unsafeTw.WriteHeader(&tar.Header{
		Name: "test-chart/escape", Typeflag: tar.TypeSymlink, Linkname: "../../outside",
	}))
	require.NoError(t, unsafeTw.Close())
	require.NoError(t, unsafeGz.Close())
	require.NoError(t, os.WriteFile(unsafePath, unsafeBuf.Bytes(), 0o644))
	require.Equal(t, chartArchiveInvalid, checkChartArchive(t.Context(), unsafePath, 0))

	// Go rejects a gzip FNAME of 512 bytes or more that GNU tar accepts;
	// that is not conclusive corruption, so the archive is not evicted.
	longNamePath := filepath.Join(t.TempDir(), "long-name.tgz")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.Name = strings.Repeat("n", 600)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "test-chart/Chart.yaml", Size: 2, Mode: 0o644}))
	_, err := tw.Write([]byte("ok"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	require.NoError(t, os.WriteFile(longNamePath, buf.Bytes(), 0o644))
	require.Equal(t, chartArchiveInconclusive, checkChartArchive(t.Context(), longNamePath, 0))
}

// observingKeyLock wraps a sync.KeyLock so that tests can observe when a key lock is acquired
// or merely attempted, without polling or sleeping.
type observingKeyLock struct {
	keysync.KeyLock
	beforeLock func(key string)
	afterLock  func(key string)
}

func (l observingKeyLock) Lock(key string) {
	if l.beforeLock != nil {
		l.beforeLock(key)
	}
	l.KeyLock.Lock(key)
	if l.afterLock != nil {
		l.afterLock(key)
	}
}

func Test_nativeHelmChart_CleanChartCacheWaitsForExtraction(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
		repoURL      = "https://example.com/charts"
	)

	// A single chart cache root is shared by every Helm client of a repo-server instance, so both
	// clients below resolve the same cached archive for the same chart and version.
	chartPaths := utilio.NewRandomizedTempPaths(t.TempDir())
	extractionLocked := make(chan string, 1)
	cleanupLockAttempt := make(chan string, 1)

	// Both clients wrap the process-wide lock, which is what helm.NewClient hands to every
	// repo-server request.
	extractor := NewClientWithLock(repoURL, HelmCreds{}, observingKeyLock{
		KeyLock:   globalLock,
		afterLock: func(key string) { extractionLocked <- key },
	}, false, "", "", WithChartPaths(chartPaths))
	cleaner := NewClientWithLock(repoURL, HelmCreds{}, observingKeyLock{
		KeyLock:    globalLock,
		beforeLock: func(key string) { cleanupLockAttempt <- key },
	}, false, "", "", WithChartPaths(chartPaths))

	nativeExtractor, ok := extractor.(*nativeHelmChart)
	require.True(t, ok)
	nativeCleaner, ok := cleaner.(*nativeHelmChart)
	require.True(t, ok)

	cachePath, err := nativeCleaner.getCachedChartPath(chartName, chartVersion)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, []byte("cached chart archive"), 0o600))

	// Simulate an in-flight ExtractChart, which holds the key lock while untarChart reads and
	// extracts the cached archive.
	nativeExtractor.repoLock.Lock(cachePath)
	require.Equal(t, cachePath, <-extractionLocked)

	cleaned := make(chan error, 1)
	go func() { cleaned <- cleaner.CleanChartCache(chartName, chartVersion) }()
	select {
	case key := <-cleanupLockAttempt:
		require.Equal(t, cachePath, key)
		require.FileExists(t, cachePath)
	case err := <-cleaned:
		require.NoError(t, err)
		t.Fatal("chart cache cleanup completed while extraction still held the archive lock")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for chart cache cleanup to attempt the archive lock")
	}

	nativeExtractor.repoLock.Unlock(cachePath)

	select {
	case err := <-cleaned:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for chart cache cleanup to complete")
	}
	require.NoFileExists(t, cachePath)
}

func Test_NewClient_SharesLockBetweenClients(t *testing.T) {
	// The repo-server creates one Helm client per request. They must all share the process-wide
	// lock, otherwise cache cleanup cannot serialize with chart extraction across requests.
	first, ok := NewClient("https://example.com/charts", HelmCreds{}, false, "", "").(*nativeHelmChart)
	require.True(t, ok)
	second, ok := NewClient("https://example.com/charts", HelmCreds{}, false, "", "").(*nativeHelmChart)
	require.True(t, ok)

	require.Equal(t, globalLock, first.repoLock)
	require.Equal(t, first.repoLock, second.repoLock)
}

func testHelmChartArchive(t *testing.T, chartName, chartVersion, values string) []byte {
	t.Helper()

	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)

	writeFile := func(name, contents string) {
		t.Helper()
		header := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(contents)),
		}
		require.NoError(t, tarWriter.WriteHeader(header))
		_, err := tarWriter.Write([]byte(contents))
		require.NoError(t, err)
	}

	writeFile(filepath.ToSlash(filepath.Join(chartName, "Chart.yaml")), fmt.Sprintf(`apiVersion: v2
name: %s
version: %s
`, chartName, chartVersion))
	writeFile(filepath.ToSlash(filepath.Join(chartName, "values.yaml")), values)

	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())
	return archive.Bytes()
}

func Test_nativeHelmChart_ExtractChartWithProvenance(t *testing.T) {
	const (
		chartName    = "test-chart"
		chartVersion = "1.0.0"
	)
	var (
		mu           sync.Mutex
		requests     = map[string]int{}
		serveProv    bool
		server       *httptest.Server
		chartArchive = testHelmChartArchive(t, chartName, chartVersion, "foo: bar\n")
	)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests[r.URL.Path]++
		switch r.URL.Path {
		case "/index.yaml":
			_, _ = fmt.Fprintf(w, "apiVersion: v1\nentries:\n  %[1]s:\n  - apiVersion: v2\n    name: %[1]s\n    version: %[2]s\n    urls:\n    - %[3]s/%[1]s-%[2]s.tgz\n", chartName, chartVersion, server.URL)
		case "/" + chartName + "-" + chartVersion + ".tgz":
			_, _ = w.Write(chartArchive)
		case "/" + chartName + "-" + chartVersion + ".tgz.prov":
			if !serveProv {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("signed provenance"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	chartPaths := utilio.NewRandomizedTempPaths(t.TempDir())
	// extract returns the chart digest and .prov saved next to the extracted chart, if any.
	extract := func(opts ...ClientOpts) (chartDigest string, prov []byte) {
		t.Helper()
		client := NewClient(server.URL, HelmCreds{}, false, "", "", append(opts, WithChartPaths(chartPaths))...)
		path, closer, err := client.ExtractChart(t.Context(), chartName, chartVersion, false, math.MaxInt64, false)
		require.NoError(t, err)
		defer utilio.Close(closer)
		chartDigest, provPath, err := ChartProvenance(path)
		require.NoError(t, err)
		if chartDigest != "" {
			prov, err = os.ReadFile(provPath)
			if !errors.Is(err, os.ErrNotExist) {
				require.NoError(t, err)
			}
		}
		return chartDigest, prov
	}
	provRequests := func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests["/"+chartName+"-"+chartVersion+".tgz.prov"]
	}
	wantDigest := godigest.FromBytes(chartArchive).String()

	chartDigest, _ := extract()
	assert.Empty(t, chartDigest, "nothing is saved without WithProvenance")
	assert.Zero(t, provRequests())

	// A missing .prov is not an error for Helm.
	chartDigest, prov := extract(WithProvenance())
	assert.Equal(t, wantDigest, chartDigest)
	assert.Nil(t, prov)
	assert.Equal(t, 1, provRequests())

	// The chart is pulled again until its .prov is cached.
	mu.Lock()
	serveProv = true
	mu.Unlock()
	chartDigest, prov = extract(WithProvenance())
	assert.Equal(t, wantDigest, chartDigest)
	assert.Equal(t, "signed provenance", string(prov))
	assert.Equal(t, 2, provRequests())

	_, prov = extract(WithProvenance())
	assert.Equal(t, "signed provenance", string(prov))
	assert.Equal(t, 2, provRequests(), "chart and .prov are served from the cache")

	client := NewClient(server.URL, HelmCreds{}, false, "", "", WithChartPaths(chartPaths))
	tgzPath, err := client.(*nativeHelmChart).getCachedChartPath(chartName, chartVersion)
	require.NoError(t, err)
	require.NoError(t, client.CleanChartCache(chartName, chartVersion))
	assert.NoFileExists(t, tgzPath)
	assert.NoFileExists(t, tgzPath+ProvenanceSuffix)
}

func Test_nativeHelmChart_ExtractChartRejectsArchiveProvenance(t *testing.T) {
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, contents := range map[string]string{
		"mychart/Chart.yaml": "apiVersion: v2\nname: mychart\nversion: 1.0.0\n",
		"mychart.prov":       "not from the repository",
	} {
		require.NoError(t, tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(contents))}))
		_, err := tarWriter.Write([]byte(contents))
		require.NoError(t, err)
	}
	require.NoError(t, tarWriter.Close())
	require.NoError(t, gzipWriter.Close())

	// Seed the cache so no repository is contacted.
	client := NewClient("https://helm.example.com", HelmCreds{}, false, "", "", WithChartPaths(utilio.NewRandomizedTempPaths(t.TempDir())), WithProvenance())
	tgzPath, err := client.(*nativeHelmChart).getCachedChartPath("mychart", "1.0.0")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(tgzPath, archive.Bytes(), 0o600))
	require.NoError(t, os.WriteFile(tgzPath+ProvenanceSuffix, []byte("signed provenance"), 0o600))

	_, _, err = client.ExtractChart(t.Context(), "mychart", "1.0.0", false, math.MaxInt64, false)
	require.EqualError(t, err, "error saving chart provenance: chart archive contains a file named like its provenance or digest")
}

func TestSaveChartProvenance(t *testing.T) {
	extractedPath := filepath.Join(t.TempDir(), "mychart")
	require.NoError(t, SaveChartProvenance(extractedPath, bytes.NewReader(make([]byte, 2*MaxProvenanceSize))))
	info, err := os.Stat(extractedPath + ProvenanceSuffix)
	require.NoError(t, err)
	assert.Equal(t, int64(MaxProvenanceSize+1), info.Size(), "enough for a reader to reject it")

	err = SaveChartProvenance(extractedPath, strings.NewReader("again"))
	require.ErrorIs(t, err, fs.ErrExist)
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), extractedPath+ChartDigestSuffix))
	require.ErrorIs(t, SaveChartDigest(extractedPath, "sha256:abc"), fs.ErrExist, "a symlink is not followed")
}
