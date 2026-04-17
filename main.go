package main

import (
	"flag"
	"io"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

type RequestLog struct {
	Time        time.Time    `json:"time"`
	URL         string       `json:"url"`
	Method      string       `json:"method"`
	RequestID   string       `json:"request_id"`
	Status      int          `json:"status"`
	RedirectURL string       `json:"redirect_url,omitempty"`
	Request     RequestInfo  `json:"request"`
	Response    ResponseInfo `json:"response"`
}

type RequestInfo struct {
	Headers map[string]string `json:"headers"`
	Cookies []string          `json:"cookies,omitempty"`
	Body    string            `json:"body,omitempty"`
}

type ResponseInfo struct {
	Headers map[string]string `json:"headers"`
	Cookies []string          `json:"cookies,omitempty"`
	Body    string            `json:"body,omitempty"`
}

var (
	requestData = make(map[string]*RequestLog)
	logger      = log.New(os.Stdout, "", log.LstdFlags)
	logFile     *os.File
)

func main() {
	var targetURL string
	var logPath string
	var headless bool

	flag.StringVar(&targetURL, "url", "", "要打开的URL (必填)")
	flag.StringVar(&logPath, "log", "./requests.log", "日志文件路径")
	flag.BoolVar(&headless, "headless", false, "无头模式")
	flag.Parse()

	if targetURL == "" {
		flag.Usage()
		os.Exit(1)
	}

	if _, err := url.Parse(targetURL); err != nil {
		logger.Fatalf("URL格式错误: %v", err)
	}

	var err error
	logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		logger.Fatalf("无法打开日志文件: %v", err)
	}
	defer logFile.Close()

	logger.SetOutput(io.MultiWriter(os.Stdout, logFile))

	u := launcher.New().Headless(headless).MustLaunch()
	browser := rod.New().ControlURL(u).MustConnect()
	defer browser.MustClose()

	logger.Println("浏览器已启动")

	page := browser.MustPage("")

	setupNetworkInterception(page)

	logger.Printf("正在打开: %s", targetURL)
	page.MustNavigate(targetURL)

	logger.Println("进入监听状态，按 Ctrl+C 退出...")

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	logger.Println("正在退出...")
}

func setupNetworkInterception(page *rod.Page) {
	page.Browser().EnableDomain("", &proto.NetworkEnable{})

	go page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			if shouldExclude(e.Request.URL) {
				return
			}

			reqHeaders := headersToMap(e.Request.Headers)
			cookies := extractCookiesFromHeaders(reqHeaders, "Cookie")

			logEntry := &RequestLog{
				Time:      time.Now(),
				URL:       e.Request.URL,
				Method:    e.Request.Method,
				RequestID: string(e.RequestID),
				Request: RequestInfo{
					Headers: reqHeaders,
					Cookies: cookies,
				},
			}

			if e.Request.PostData != "" {
				logEntry.Request.Body = e.Request.PostData
			}

			requestData[string(e.RequestID)] = logEntry
		},

		func(e *proto.NetworkRequestWillBeSentExtraInfo) {
			logEntry, exists := requestData[string(e.RequestID)]
			if !exists {
				return
			}

			if e.AssociatedCookies != nil {
				for _, cookie := range e.AssociatedCookies {
					cookieStr := formatCookie(cookie.Cookie)
					logEntry.Request.Cookies = append(logEntry.Request.Cookies, cookieStr)
				}
			}
		},

		func(e *proto.NetworkResponseReceived) {
			logEntry, exists := requestData[string(e.RequestID)]
			if !exists {
				return
			}

			respHeaders := headersToMap(e.Response.Headers)
			cookies := extractCookiesFromHeaders(respHeaders, "Set-Cookie")

			logEntry.Status = e.Response.Status
			logEntry.Response = ResponseInfo{
				Headers: respHeaders,
				Cookies: cookies,
			}

			if logEntry.Status >= 300 && logEntry.Status < 400 {
				if location, ok := respHeaders["Location"]; ok {
					logEntry.RedirectURL = location
				}
			}

			go func() {
				reply, err := (proto.NetworkGetResponseBody{RequestID: e.RequestID}).Call(page)
				if err != nil {
					return
				}

				if reply != nil && reply.Body != "" {
					if reply.Base64Encoded {
						logEntry.Response.Body = "[Base64 Encoded]"
					} else {
						logEntry.Response.Body = truncateBody(reply.Body, 10000)
					}
				}
			}()
		},

		func(e *proto.NetworkLoadingFinished) {
			logEntry, exists := requestData[string(e.RequestID)]
			if exists {
				logRequest(logEntry)
				delete(requestData, string(e.RequestID))
			}
		},

		func(e *proto.NetworkLoadingFailed) {
			logEntry, exists := requestData[string(e.RequestID)]
			if exists {
				logRequest(logEntry)
				delete(requestData, string(e.RequestID))
			}
		},
	)()
}

func shouldExclude(urlStr string) bool {
	ext := filepath.Ext(urlStr)
	if ext == "" {
		return false
	}
	ext = strings.ToLower(ext[1:])
	excludeExts := map[string]bool{
		"js":    true,
		"css":   true,
		"png":   true,
		"jpg":   true,
		"jpeg":  true,
		"gif":   true,
		"svg":   true,
		"webp":  true,
		"woff":  true,
		"woff2": true,
		"ttf":   true,
		"eot":   true,
		"mp4":   true,
		"webm":  true,
		"mp3":   true,
		"ico":   true,
	}
	return excludeExts[ext]
}

func extractCookiesFromHeaders(headers map[string]string, headerName string) []string {
	var cookies []string
	for k, v := range headers {
		if strings.EqualFold(k, headerName) {
			if headerName == "Set-Cookie" {
				cookies = append(cookies, v)
			} else {
				cookieParts := strings.Split(v, ";")
				for _, part := range cookieParts {
					part = strings.TrimSpace(part)
					if part != "" {
						cookies = append(cookies, part)
					}
				}
			}
		}
	}
	return cookies
}

func formatCookie(cookie *proto.NetworkCookie) string {
	var sb strings.Builder
	sb.WriteString(cookie.Name)
	sb.WriteString("=")
	sb.WriteString(cookie.Value)
	if cookie.Domain != "" {
		sb.WriteString("; Domain=")
		sb.WriteString(cookie.Domain)
	}
	if cookie.Path != "" {
		sb.WriteString("; Path=")
		sb.WriteString(cookie.Path)
	}
	if cookie.Expires > 0 {
		expiresTime := time.Unix(int64(cookie.Expires), 0)
		sb.WriteString("; Expires=")
		sb.WriteString(expiresTime.Format(time.RFC1123))
	}
	if cookie.Secure {
		sb.WriteString("; Secure")
	}
	if cookie.HTTPOnly {
		sb.WriteString("; HttpOnly")
	}
	if cookie.SameSite != "" {
		sb.WriteString("; SameSite=")
		sb.WriteString(string(cookie.SameSite))
	}
	return sb.String()
}

func headersToMap(headers interface{}) map[string]string {
	result := make(map[string]string)
	if h, ok := headers.(map[string]string); ok {
		return h
	}
	if h, ok := headers.(map[string]interface{}); ok {
		for k, v := range h {
			if s, ok := v.(string); ok {
				result[k] = s
			}
		}
	}
	return result
}

func truncateBody(body string, maxLen int) string {
	if len(body) <= maxLen {
		return body
	}
	return body[:maxLen] + "...[truncated]"
}

func logRequest(logEntry *RequestLog) {
	logger.Printf("========== %s ==========", logEntry.Time.Format(time.RFC3339))
	logger.Printf("URL: %s", logEntry.URL)
	logger.Printf("Method: %s", logEntry.Method)
	logger.Printf("Status: %d", logEntry.Status)
	logger.Printf("Request ID: %s", logEntry.RequestID)

	if logEntry.RedirectURL != "" {
		logger.Printf("Redirect URL: %s", logEntry.RedirectURL)
	}

	logger.Println("--- Request Headers ---")
	for k, v := range logEntry.Request.Headers {
		logger.Printf("  %s: %s", k, v)
	}

	if len(logEntry.Request.Cookies) > 0 {
		logger.Println("--- Request Cookies ---")
		for _, cookie := range logEntry.Request.Cookies {
			logger.Printf("  %s", cookie)
		}
	}

	if logEntry.Request.Body != "" {
		logger.Println("--- Request Body ---")
		logger.Println(logEntry.Request.Body)
	}

	logger.Println("--- Response Headers ---")
	for k, v := range logEntry.Response.Headers {
		logger.Printf("  %s: %s", k, v)
	}

	if len(logEntry.Response.Cookies) > 0 {
		logger.Println("--- Response Cookies ---")
		for _, cookie := range logEntry.Response.Cookies {
			logger.Printf("  %s", cookie)
		}
	}

	if logEntry.Response.Body != "" {
		logger.Println("--- Response Body ---")
		logger.Println(logEntry.Response.Body)
	}

	logger.Println("==========================")
	logger.Println()
}
