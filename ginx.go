// Package ginx 提供与业务无关的通用 gin 请求参数处理能力：解决 gin 请求 body 只能读取一次的痛点
// （读取后回填，使后续 ShouldBind 仍可读）、按 Content-Type 解析 body、单值 header 校验、只绑 body
// 不混入 query，以及用 http.MaxBytesReader 对 body 设硬上限等。
//
// 这些函数不含任何业务语义，按请求在 gin.Context 上缓存解析结果，适合作为各服务的通用请求处理底座。
//
// ParseBody 支持探测 application/json 与 application/x-www-form-urlencoded。BindBody 还支持
// Gin 原生绑定器可处理的请求体，包括 multipart/form-data。
//
// 并发安全：与 gin.Context 本身一致。本包函数会替换 c.Request.Body 并更新表单缓存，
// 必须在处理该请求的 handler goroutine 内调用，不得跨 goroutine 并发操作同一个 Context。
package ginx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	gtkitjson "github.com/gtkit/json/v2"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
)

// MaxBodyBytes 是 ParseBody 允许读取并解析的请求 body 软上限，超过则视为不可解析、返回空结果。
// 它只约束本包的解析行为；如需对整个请求生命周期施加硬上限，请用 LimitRequestBody。
const MaxBodyBytes = 8 * 1024

// 本包支持解析的两种 body Content-Type，供调用方传给 RequireContentType 等，避免手写字符串。
const (
	// ContentTypeJSON 即 application/json。
	ContentTypeJSON = "application/json"
	// ContentTypeForm 即 application/x-www-form-urlencoded。
	ContentTypeForm = "application/x-www-form-urlencoded"
)

// ctxKeyBodyParseCache 是 body 解析结果在 gin.Context 上的缓存键，使同一请求内只解析一次 body。
const ctxKeyBodyParseCache = "ginx.body_parse_cache"

// ctxKeyBodyLimitState 是硬限长溢出状态在 gin.Context 上的存储键。LimitRequestBody 包装的 reader
// 在底层读到 *http.MaxBytesError 时把它记到这里，使超限识别不依赖各 JSON backend 是否保留该错误。
const ctxKeyBodyLimitState = "ginx.body_limit_state"

var (
	// ErrDuplicateHeader 表示同一 header 出现了多个非空值。
	ErrDuplicateHeader = errors.New("header provided multiple times")
	// ErrInvalidHeaderValue 表示 header 的值非法（如含逗号的多值形式）。
	ErrInvalidHeaderValue = errors.New("header contains invalid value")
	// ErrInvalidBindContext 表示 BindBody 收到的 context / Request / URL 为 nil，无法绑定。
	ErrInvalidBindContext = errors.New("invalid bind body context")
	// ErrNoBody 表示请求没有可解析的 body：context 或 body 为 nil，或方法为 GET/HEAD。
	ErrNoBody = errors.New("request has no parsable body")
	// ErrBodyTooLarge 表示请求 body 长度超过 MaxBodyBytes 软上限，ParseBody 拒绝解析。
	ErrBodyTooLarge = errors.New("request body exceeds MaxBodyBytes")
	// ErrUnsupportedContentType 表示 Content-Type 不在 ParseBody 支持的类型范围内。
	ErrUnsupportedContentType = errors.New("unsupported content type")
	// ErrMalformedBody 表示 body 语法非法：JSON 语法错误、JSON 尾部存在多余数据或 form 编码非法，
	// 底层解析错误可经 errors.As / Unwrap 获取。
	ErrMalformedBody = errors.New("malformed request body")
)

// BodySources 承载一次请求 body 的解析结果：Available 表示是否解析成功，JSON 与 Form 分别对应
// application/json 与 application/x-www-form-urlencoded 两种 body 的解析产物（另一种为 nil）。
// JSON 中的数字以 json.Number 承载（UseNumber 解码），原样保留 body 中的字面量。
//
// Err 在 Available 为 false 时说明失败原因，可用 errors.Is 判定 ErrNoBody、ErrBodyTooLarge、
// ErrUnsupportedContentType、ErrMalformedBody（body 读取失败时为相应读取错误的包装）；
// Available 为 true 时恒为 nil。结果按请求缓存，同一请求内重复调用返回相同的 Err。
type BodySources struct {
	Available bool
	JSON      map[string]any
	Form      url.Values
	Err       error
}

// ParseBody 解析请求 body 并按请求缓存结果（同一请求内多次调用只读取/解析一次 body）。命中缓存直接
// 返回；否则经跳过判断（nil body、GET/HEAD、ContentLength 超 MaxBodyBytes）、限长读取并回填 body 后
// 按 Content-Type 解析。任一环节失败或不支持的类型均返回 Available 为 false 的结果，
// 失败原因经 Err 字段透出（见 BodySources）。
func ParseBody(c *gin.Context) (sources BodySources) {
	if c == nil {
		return BodySources{Err: ErrNoBody}
	}
	if v, ok := c.Get(ctxKeyBodyParseCache); ok {
		if cached, typeOK := v.(BodySources); typeOK {
			return cached
		}
	}
	if err := skipBodyParse(c); err != nil {
		sources = BodySources{Err: err}
		c.Set(ctxKeyBodyParseCache, sources)
		return
	}

	rawBody, err := readAndRestoreBody(c)
	if err != nil {
		sources = BodySources{Err: err}
		c.Set(ctxKeyBodyParseCache, sources)
		return
	}
	if len(rawBody) > MaxBodyBytes {
		sources = BodySources{Err: ErrBodyTooLarge}
		c.Set(ctxKeyBodyParseCache, sources)
		return
	}

	sources = parseRawBodySources(c.ContentType(), rawBody)
	c.Set(ctxKeyBodyParseCache, sources)
	return
}

// BodyString 从请求 body 中读取指定字段并转为字符串：JSON body 支持 string/bool/number/Stringer
// 等标量类型，form body 取对应键值；body 不可解析时返回空串。
func BodyString(c *gin.Context, field string) string {
	sources := ParseBody(c)
	if !sources.Available {
		return ""
	}
	if v := jsonScalarString(sources.JSON[field]); v != "" {
		return v
	}
	return strings.TrimSpace(sources.Form.Get(field))
}

// jsonScalarString 将 JSON 解码出的标量值（string/bool/fmt.Stringer/float64）转为去除首尾空白的
// 字符串；非标量或不支持的类型返回空串。数字经 UseNumber 解码为 json.Number（fmt.Stringer），
// 原样返回 body 中的字面量；float64 分支仅作为后端不支持 UseNumber 时的防御。
func jsonScalarString(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case fmt.Stringer:
		return strings.TrimSpace(v.String())
	default:
		return ""
	}
}

// BindBody 按不区分大小写的媒体类型使用 Gin 原生绑定器读取请求 body。表单字段只取自 body，
// 包括上游已经解析表单的请求。context、Request 或 URL 为 nil 时返回 ErrInvalidBindContext。
//
// 绑定会消费 body 流。需要先探取字段时可先调用 ParseBody，需要反复绑定时可用 BindBodyCached。
// 先前的读取失败仍可通过错误链判定。
func BindBody(c *gin.Context, obj any) error {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return ErrInvalidBindContext
	}
	if failed, ok := c.Request.Body.(*failedBody); ok {
		return fmt.Errorf("bind body: %w", failed.err)
	}

	err := bindRequestBody(c.Request, c.ContentType(), obj)
	// 部分 JSON 后端会吞掉或改写读取错误，优先返回 reader 层观察到的硬限长错误。
	if maxErr := requestBodyLimitError(c); maxErr != nil {
		return fmt.Errorf("bind body: %w", maxErr)
	}
	if err != nil {
		return fmt.Errorf("bind body: %w", err)
	}
	return nil
}

func bindRequestBody(req *http.Request, contentType string, obj any) error {
	binder := binding.Default(req.Method, strings.ToLower(contentType))
	switch binder {
	case binding.Form:
		binder = binding.FormPost
	case binding.FormMultipart:
	default:
		return binder.Bind(req, obj)
	}

	bodyRequest := *req
	if bodyRequest.Form == nil {
		// 让 ParseForm 跳过 URL 查询，已解析的 Form 继续接收 multipart 字段。
		bodyRequest.Form = make(url.Values)
	}
	err := binder.Bind(&bodyRequest, obj)
	// 归还解析后的表单，HTTP 服务器会通过原请求的 MultipartForm 清理临时文件。
	req.PostForm = bodyRequest.PostForm
	req.MultipartForm = bodyRequest.MultipartForm
	return err
}

// LimitRequestBody 用 http.MaxBytesReader 为请求 body 设置硬上限 maxBytes：调用后，任何对 body
// 的读取（包括下游 c.ShouldBind / BindBody）一旦累计超过 maxBytes，都会立即返回 *http.MaxBytesError
// 并停止继续读入内存，从根上防御超大 body 撑爆内存，必要时还会关闭连接。
// 这与软上限 MaxBodyBytes 不同：MaxBodyBytes 仅用于本包解析时按长度跳过、不约束下游读取，而本函数的
// 限制对整个请求生命周期生效。应在读取或绑定 body 之前调用（如路由进入处或 handler 开头）。
// maxBytes <= 0 或无 body 时直接返回、不设限。
func LimitRequestBody(c *gin.Context, maxBytes int64) {
	if c == nil || c.Request == nil || c.Request.Body == nil || maxBytes <= 0 {
		return
	}
	state := &bodyLimitState{}
	inner := http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	c.Request.Body = &limitedBodyReader{inner: inner, state: state}
	c.Set(ctxKeyBodyLimitState, state)
}

// IsRequestBodyTooLarge 判断 err 链中是否含 *http.MaxBytesError，即请求 body 是否超过了
// LimitRequestBody 设定的硬上限，便于上游据此返回 413 Request Entity Too Large。
func IsRequestBodyTooLarge(err error) bool {
	_, ok := errors.AsType[*http.MaxBytesError](err)
	return ok
}

// bodyLimitState 保存底层 http.MaxBytesReader 的错误，使 BindBody 可统一判定硬限长，
// 包括底层 JSON 解码器改写错误或提前结束的情况。
type bodyLimitState struct {
	maxErr *http.MaxBytesError
}

// limitedBodyReader 包装 http.MaxBytesReader：透传读取与关闭语义，同时在读到 *http.MaxBytesError
// 时把它记入 state，使硬上限识别不依赖下游解码器是否保留该错误。
type limitedBodyReader struct {
	inner io.ReadCloser
	state *bodyLimitState
}

// Read 透传底层读取并保留其原始错误（含 io.EOF）；读到硬上限错误时记入 state。
//
//nolint:wrapcheck // Preserve io.Reader sentinel errors such as io.EOF and *http.MaxBytesError.
func (l *limitedBodyReader) Read(p []byte) (int, error) {
	n, err := l.inner.Read(p)
	if err != nil {
		if maxErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
			l.state.maxErr = maxErr
		}
	}
	return n, err
}

// Close 透传底层 body 的关闭语义。
//
//nolint:wrapcheck // Preserve the wrapped body close semantics.
func (l *limitedBodyReader) Close() error {
	return l.inner.Close()
}

// requestBodyLimitError 返回本请求在读取 body 过程中捕获到的硬上限错误；未设硬上限或未超限时返回 nil。
func requestBodyLimitError(c *gin.Context) *http.MaxBytesError {
	if c == nil {
		return nil
	}
	v, ok := c.Get(ctxKeyBodyLimitState)
	if !ok {
		return nil
	}
	state, ok := v.(*bodyLimitState)
	if !ok {
		return nil
	}
	return state.maxErr
}

// ContextValue 从 gin.Context 的键值存储中读取 key 关联的值并以类型 T 返回。
// 常用于中间件注入的值（如用户 ID、角色等）；key 不存在或类型不匹配时返回 (zero, false)。
func ContextValue[T any](c *gin.Context, key string) (val T, ok bool) {
	if c == nil {
		return val, false
	}
	v, ok := c.Get(key)
	if !ok {
		return val, false
	}
	val, ok = v.(T)
	return val, ok
}

// SingleValueHeader 读取并校验单值 header：去空白后忽略空值，值含逗号视为非法
// （ErrInvalidHeaderValue），出现多个非空值视为重复（ErrDuplicateHeader）。
// 恰好一个非空值时返回该值，全部为空时返回空串且无错误。
func SingleValueHeader(c *gin.Context, headerKey string) (string, error) {
	if c == nil || c.Request == nil {
		return "", nil
	}
	values := c.Request.Header.Values(headerKey)
	nonEmpty := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if strings.Contains(value, ",") {
			return "", ErrInvalidHeaderValue
		}
		nonEmpty = append(nonEmpty, value)
	}
	if len(nonEmpty) > 1 {
		return "", ErrDuplicateHeader
	}
	if len(nonEmpty) == 1 {
		return nonEmpty[0], nil
	}
	return "", nil
}

// Header 读取单值 header 并解析为 T。去空白后忽略空值，值含逗号视为非法、多个非空值视为重复，
// 均返回 def。需要严格校验时请使用 SingleValueHeader。
func Header[T Scalar](c *gin.Context, key string, def T) T {
	v, err := SingleValueHeader(c, key)
	if err != nil || v == "" {
		return def
	}
	return parseScalar(v, def)
}

// skipBodyParse 判断是否应跳过 body 解析，返回跳过原因：body 为 nil、GET/HEAD 方法返回 ErrNoBody，
// ContentLength 超过 MaxBodyBytes 返回 ErrBodyTooLarge，可解析时返回 nil。
func skipBodyParse(c *gin.Context) error {
	if c.Request == nil || c.Request.Body == nil {
		return ErrNoBody
	}
	if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
		return ErrNoBody
	}
	if c.Request.ContentLength > int64(MaxBodyBytes) {
		return ErrBodyTooLarge
	}
	return nil
}

// parseRawBodySources 按 Content-Type 解析原始 body：application/json 以 UseNumber 解析为
// map（数字保留原始字面量、不丢精度），application/x-www-form-urlencoded 解析为 url.Values；
// 其他类型或解析失败返回 Available 为 false 并携带相应 Err。
func parseRawBodySources(contentType string, rawBody []byte) BodySources {
	switch strings.ToLower(contentType) {
	case ContentTypeJSON:
		dec := gtkitjson.NewDecoder(bytes.NewReader(rawBody))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return BodySources{Err: fmt.Errorf("%w: %w", ErrMalformedBody, err)}
		}
		// 用标准库校验完整文档，使顶层尾部的处理在各 JSON 后端一致。
		if !json.Valid(rawBody) {
			return BodySources{Err: fmt.Errorf("%w: unexpected trailing data", ErrMalformedBody)}
		}
		return BodySources{Available: true, JSON: m}
	case ContentTypeForm:
		values, err := url.ParseQuery(string(rawBody))
		if err != nil {
			return BodySources{Err: fmt.Errorf("%w: %w", ErrMalformedBody, err)}
		}
		return BodySources{Available: true, Form: values}
	default:
		return BodySources{Err: ErrUnsupportedContentType}
	}
}

// readAndRestoreBody 探测至多 MaxBodyBytes+1 字节，成功时回填已读内容。
// 读满探测额度时继续保留原流的未读部分，发生读取错误时保留底层错误。
func readAndRestoreBody(c *gin.Context) ([]byte, error) {
	body := c.Request.Body
	raw, err := io.ReadAll(io.LimitReader(body, int64(MaxBodyBytes)+1))
	if err != nil {
		preserveBodyReadError(c.Request, err)
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(raw) > MaxBodyBytes {
		c.Request.Body = newMultiReadCloser(io.MultiReader(bytes.NewReader(raw), body), body)
	} else {
		c.Request.Body = newMultiReadCloser(bytes.NewReader(raw), body)
	}
	return raw, nil
}

type failedBody struct {
	io.Closer
	err error
}

// Read 直接返回已知的读取错误，避免下游把已读前缀当成完整请求体。
func (b *failedBody) Read([]byte) (int, error) {
	return 0, b.err
}

func preserveBodyReadError(req *http.Request, err error) {
	if _, failed := req.Body.(*failedBody); !failed {
		req.Body = &failedBody{Closer: req.Body, err: err}
	}
}

type multiReadCloser struct {
	reader io.Reader
	closer io.Closer
}

// newMultiReadCloser 用 reader 作为读取源、closer 作为关闭源，构造一个 io.ReadCloser，
// 使读取与关闭来源解耦，在不丢失原始 body Close 语义的前提下替换已被读取的 body。
func newMultiReadCloser(r io.Reader, c io.Closer) io.ReadCloser {
	return &multiReadCloser{reader: r, closer: c}
}

// Read 从 reader 读取，直接透传底层错误以保留 io.EOF 等哨兵错误。
//
//nolint:wrapcheck // Preserve io.Reader sentinel errors such as io.EOF.
func (m *multiReadCloser) Read(p []byte) (int, error) {
	return m.reader.Read(p)
}

// Close 调用 closer 关闭原始 body，直接透传其错误以保留底层关闭语义。
//
//nolint:wrapcheck // Preserve the wrapped body close semantics.
func (m *multiReadCloser) Close() error {
	return m.closer.Close()
}
