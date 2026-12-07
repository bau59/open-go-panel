package yandexdisk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const PartSize int64 = 900 * 1024 * 1024

var ErrNotFound = errors.New("Yandex Disk resource not found")

// APIError retains the operation and safe diagnostic fields returned by Disk API.
type APIError struct {
	Method      string
	Endpoint    string
	Path        string
	StatusCode  int
	Attempts    int
	Code        string
	Description string
}

func (e *APIError) Error() string {
	status := http.StatusText(e.StatusCode)
	message := fmt.Sprintf("disk API %s %s path %s: HTTP %d", e.Method, e.Endpoint, e.Path, e.StatusCode)
	if status != "" {
		message += " " + status
	}
	if e.Code != "" {
		message += " (" + e.Code + ")"
	}
	if e.Attempts > 1 {
		message += fmt.Sprintf(" after %d attempts", e.Attempts)
	}
	if e.Description != "" {
		message += ": " + e.Description
	}
	return message
}

const apiRequestMaxAttempts = 5

// Uploads are serialized per panel process. This avoids competing multipart
// transfers from SQL backups and server snapshots sharing one Disk account.
var uploadGate = make(chan struct{}, 1)

func acquireUpload(ctx context.Context) error {
	select {
	case uploadGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseUpload() {
	<-uploadGate
}

func apiErrorFromResponse(method, endpoint, remote string, res *http.Response) *APIError {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 8<<10))
	var payload struct {
		Error       string `json:"error"`
		Description string `json:"description"`
		Message     string `json:"message"`
	}
	_ = json.Unmarshal(body, &payload)
	description := payload.Description
	if description == "" {
		description = payload.Message
	}
	if description == "" {
		description = string(body)
	}
	description = strings.Join(strings.Fields(description), " ")
	if runes := []rune(description); len(runes) > 512 {
		description = string(runes[:512])
	}
	return &APIError{
		Method: method, Endpoint: "/v1/disk/resources" + endpoint,
		Path: remote, StatusCode: res.StatusCode, Code: payload.Error, Description: description,
	}
}

func apiRetryDelay(retryAfter string, attempt int) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds >= 0 {
		return time.Duration(min(seconds, 10)) * time.Second
	}
	if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay := time.Until(retryAt)
		if delay < 0 {
			return 0
		}
		return min(delay, 10*time.Second)
	}
	return min(time.Second<<attempt, 10*time.Second)
}

func waitContext(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type Client struct {
	Token string
	HTTP *http.Client
}

type Part struct {
	Name string `json:"name"`
	Size int64 `json:"size"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Version int `json:"version"`
	Size int64 `json:"size"`
	Parts []Part `json:"parts"`
}

func (c Client) request(ctx context.Context, method, endpoint, remote string, out any) error {
	values := url.Values{"path": {remote}}
	if endpoint == "/upload" {
		values.Set("overwrite", "true")
	}
	if method == http.MethodDelete {
		values.Set("permanently", "true")
	}
	u := "https://cloud-api.yandex.net/v1/disk/resources" + endpoint + "?" + values.Encode()

	for attempt := 0; attempt < apiRequestMaxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return fmt.Errorf("create disk API request %s path %s: %w", endpoint, remote, err)
		}
		req.Header.Set("Authorization", "OAuth "+c.Token)
		res, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("disk API %s %s path %s: %w", method, endpoint, remote, err)
		}
		if res.StatusCode == http.StatusNotFound {
			res.Body.Close()
			return fmt.Errorf("%w: %s %s path %s", ErrNotFound, method, endpoint, remote)
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			apiErr := apiErrorFromResponse(method, endpoint, remote, res)
			apiErr.Attempts = attempt + 1
			retryAfter := res.Header.Get("Retry-After")
			res.Body.Close()
			if apiErr.StatusCode == http.StatusLocked && (method == http.MethodGet || method == http.MethodPut) && attempt+1 < apiRequestMaxAttempts {
				if err := waitContext(ctx, apiRetryDelay(retryAfter, attempt)); err != nil {
					return fmt.Errorf("%w (retry interrupted: %v)", apiErr, err)
				}
				continue
			}
			return apiErr
		}
		if out != nil {
			err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
			res.Body.Close()
			if err != nil {
				return fmt.Errorf("decode disk API response %s path %s: %w", endpoint, remote, err)
			}
			return nil
		}
		res.Body.Close()
		return nil
	}
	return fmt.Errorf("disk API %s %s path %s: retry attempts exhausted", method, endpoint, remote)
}

func New(token string) Client {
	return Client{Token:token, HTTP:&http.Client{Transport:&http.Transport{Proxy:http.ProxyFromEnvironment, ResponseHeaderTimeout: 2*time.Minute, TLSHandshakeTimeout: 15*time.Second}, CheckRedirect:func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Check creates the destination if needed and verifies its accessibility.
func (c Client) Check(ctx context.Context, remote string) error {
	prefix, relative, ok := strings.Cut(remote,":/")
	if !ok || (prefix!="app" && prefix!="disk") || relative=="" { return fmt.Errorf("expected app:/ or disk:/ backup directory") }
	dir := prefix+":/"
	for _, segment := range strings.Split(relative,"/") {
		if segment=="" || segment=="." || segment==".." || strings.ContainsAny(segment,"\\\r\n") { return fmt.Errorf("invalid backup directory") }
		dir = strings.TrimSuffix(dir,"/")+"/"+segment
		if err := c.mkdir(ctx,dir); err != nil { return err }
	}
	return nil
}

func (c Client) mkdir(ctx context.Context, remote string) error {
	var meta struct {
		Type string `json:"type"`
	}
	if err := c.request(ctx, http.MethodGet, "", remote, &meta); err == nil {
		if meta.Type != "dir" {
			return fmt.Errorf("backup path is not a directory")
		}
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}

	createErr := c.request(ctx, http.MethodPut, "", remote, nil)
	if createErr == nil {
		return nil
	}

	// Another panel may have created the same parent between GET and PUT.
	// Accept that race only after verifying that the resulting resource is a directory.
	var after struct {
		Type string `json:"type"`
	}
	verifyErr := c.request(ctx, http.MethodGet, "", remote, &after)
	if verifyErr == nil {
		if after.Type == "dir" {
			return nil
		}
		return fmt.Errorf("%w; resource exists but is %q, not a directory", createErr, after.Type)
	}
	if !errors.Is(verifyErr, ErrNotFound) {
		return errors.Join(createErr, fmt.Errorf("verify directory after create: %w", verifyErr))
	}
	return createErr
}

func (c Client) upload(ctx context.Context, remote string, size int64, reader io.Reader) error {
	var link struct {
		Href string `json:"href"`
	}
	if err := c.request(ctx, http.MethodGet, "/upload", remote, &link); err != nil {
		return err
	}
	u, err := url.Parse(link.Href)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("invalid upload URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, link.Href, reader)
	if err != nil {
		return fmt.Errorf("invalid upload request")
	}
	req.ContentLength = size
	h := sha256.New()
	req.Body = io.NopCloser(io.TeeReader(reader, h))
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("disk upload failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("disk upload: HTTP %d", res.StatusCode)
	}
	res.Body.Close()

	want := hex.EncodeToString(h.Sum(nil))
	var lastVerifyErr error
	for attempt := 0; attempt < 10; attempt++ {
		var existing struct {
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		}
		lastVerifyErr = c.request(ctx, http.MethodGet, "", remote, &existing)
		if lastVerifyErr == nil && existing.Size == size && strings.EqualFold(existing.SHA256, want) {
			return nil
		}
		if lastVerifyErr != nil && !errors.Is(lastVerifyErr, ErrNotFound) {
			return fmt.Errorf("verify uploaded file %s: %w", remote, lastVerifyErr)
		}
		if attempt == 9 {
			break
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if lastVerifyErr != nil {
		return fmt.Errorf("uploaded file checksum or size could not be verified: %w", lastVerifyErr)
	}
	return fmt.Errorf("uploaded file checksum or size could not be verified")
}

// UploadArchive publishes a manifest only after all parts have been uploaded.
// The caller must supply a unique snapshot directory and an immutable archive.
func (c Client) UploadArchive(ctx context.Context, remote, filename string) (Manifest,error) {
	m := Manifest{Version:1}
	if err := acquireUpload(ctx); err != nil {
		return m, err
	}
	defer releaseUpload()
	if err := c.Check(ctx,remote); err != nil { return m,err }
	f, err := os.Open(filename)
	if err != nil { return m,err }
	defer f.Close()
	info, err := f.Stat()
	if err != nil { return m,err }
	if !info.Mode().IsRegular() || info.Size()==0 { return m,fmt.Errorf("backup must be a nonempty regular file") }
	m.Size=info.Size()
	for offset:=int64(0); offset<m.Size; {
		if err:=ctx.Err(); err!=nil { return m,err }
		n:=min(PartSize,m.Size-offset)
		part:=Part{Name:fmt.Sprintf("archive.part%06d",len(m.Parts)+1),Size:n}
		h:=sha256.New()
		if _,err:=io.Copy(h,io.NewSectionReader(f,offset,n)); err!=nil { return m,err }
		part.SHA256=hex.EncodeToString(h.Sum(nil))
		var uploadErr error
		var existing struct { Size int64 `json:"size"`; SHA256 string `json:"sha256"` }
		lookupErr := c.request(ctx, http.MethodGet, "", remote+"/"+part.Name, &existing)
		if lookupErr == nil && existing.Size == n && strings.EqualFold(existing.SHA256, part.SHA256) {
			m.Parts = append(m.Parts, part)
			offset += n
			continue
		}
		if lookupErr != nil && !errors.Is(lookupErr, ErrNotFound) {
			return m, fmt.Errorf("check existing part %s: %w", part.Name, lookupErr)
		}
		for attempt:=0;attempt<3;attempt++ {
			uploadErr=c.upload(ctx,remote+"/"+path.Base(part.Name),n,io.NewSectionReader(f,offset,n))
			if uploadErr==nil { break }
			if ctx.Err()!=nil { return m,ctx.Err() }
		}
		if uploadErr!=nil { return m,uploadErr }
		m.Parts=append(m.Parts,part)
		offset+=n
	}
	data,err:=json.Marshal(m)
	if err!=nil { return m,err }
	if err:=c.upload(ctx,remote+"/manifest.json",int64(len(data)),bytes.NewReader(data));err!=nil { return m,err }
	return m,nil
}

// DownloadArchive reconstructs a published archive into an exclusive temporary
// file, verifies all parts, then publishes it without replacing an existing file.
func (c Client) DownloadArchive(ctx context.Context, remote, filename string) error {
	tmp,err:=os.CreateTemp(filepath.Dir(filename),".ogp-restore-*")
	if err!=nil{return err}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err:=c.DownloadArchiveTo(ctx,remote,tmp);err!=nil{return err}
	if err:=tmp.Sync();err!=nil{return err}
	if err:=tmp.Close();err!=nil{return err}
	return os.Link(tmp.Name(),filename)
}

// DownloadArchiveTo verifies each part while transferring it into a caller's
// private staging stream. The caller must not publish the output on error.
func (c Client) DownloadArchiveTo(ctx context.Context,remote string,dst io.Writer)error{
    m,err:=c.ArchiveManifest(ctx,remote)
    if err!=nil{return err}
	for _,p:=range m.Parts{
		res,err:=c.download(ctx,remote+"/"+p.Name)
		if err!=nil{return err}
		h:=sha256.New()
		n,copyErr:=io.Copy(io.MultiWriter(dst,h),io.LimitReader(res.Body,p.Size+1))
		res.Body.Close()
		if copyErr!=nil{return copyErr}
		if n!=p.Size||hex.EncodeToString(h.Sum(nil))!=p.SHA256{return fmt.Errorf("part verification failed: %s",p.Name)}
	}
	return nil
}

func (c Client) download(ctx context.Context,remote string)(*http.Response,error){
	var link struct{Href string `json:"href"`}
	if err:=c.request(ctx,"GET","/download",remote,&link);err!=nil{return nil,err}
	u,err:=url.Parse(link.Href)
	if err!=nil||u.Scheme!="https"||u.Hostname()==""||u.User!=nil{return nil,fmt.Errorf("invalid download URL")}
	req,err:=http.NewRequestWithContext(ctx,"GET",link.Href,nil)
	if err!=nil{return nil,fmt.Errorf("invalid download request")}
	// The API client rejects redirects to protect OAuth credentials. Signed
	// download URLs are separate, unauthenticated requests and may redirect
	// to a storage node. Keep the same transport but permit HTTPS redirects.
	transfer:=*c.HTTP
	transfer.CheckRedirect=func(next *http.Request,via []*http.Request)error{
		if len(via)>=10||next.URL.Scheme!="https"||next.URL.Hostname()==""||next.URL.User!=nil{
			return fmt.Errorf("unsafe download redirect")
		}
		next.Header.Del("Authorization")
		next.Header.Del("Cookie")
		next.Header.Del("Referer")
		return nil
	}
	transfer.Jar=nil
	res,err:=transfer.Do(req)
	if err!=nil{return nil,fmt.Errorf("disk download failed")}
	if res.StatusCode!=200{res.Body.Close();if res.StatusCode==404{return nil,ErrNotFound};return nil,fmt.Errorf("disk download: HTTP %d",res.StatusCode)}
	return res,nil
}

// PutJSON publishes a small completion index after its referenced archives.
func (c Client) PutJSON(ctx context.Context, remote string, value any) error {
	if err := acquireUpload(ctx); err != nil {
		return err
	}
	defer releaseUpload()
	return c.putJSON(ctx, remote, value)
}

func (c Client) putJSON(ctx context.Context, remote string, value any) error {
	data,err:=json.Marshal(value)
	if err!=nil{return err}
	if len(data)>4<<20{return fmt.Errorf("snapshot index too large")}
	return c.upload(ctx,remote,int64(len(data)),bytes.NewReader(data))
}

func (c Client) GetJSON(ctx context.Context,remote string,out any) error {
	res,err:=c.download(ctx,remote)
	if err!=nil{return err}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body,4<<20)).Decode(out)
}

// ListDirectories lists immediate child directories with pagination.
func (c Client) ListDirectories(ctx context.Context,remote string)([]string,error){
	var names []string
	for offset:=0;;{
		values:=url.Values{"path":{remote},"limit":{"100"},"offset":{fmt.Sprint(offset)}}
		req,err:=http.NewRequestWithContext(ctx,"GET","https://cloud-api.yandex.net/v1/disk/resources?"+values.Encode(),nil)
		if err!=nil{return nil,err}
		req.Header.Set("Authorization","OAuth "+c.Token)
		res,err:=c.HTTP.Do(req)
		if err!=nil{return nil,fmt.Errorf("disk directory listing failed")}
		if res.StatusCode!=200{res.Body.Close();if res.StatusCode==404{return nil,ErrNotFound};return nil,fmt.Errorf("disk listing: HTTP %d",res.StatusCode)}
		var data struct{Embedded struct{Items []struct{Name string `json:"name"`;Type string `json:"type"`} `json:"items"`;Total int `json:"total"`} `json:"_embedded"`}
		err=json.NewDecoder(io.LimitReader(res.Body,8<<20)).Decode(&data)
		res.Body.Close()
		if err!=nil{return nil,err}
		for _,item:=range data.Embedded.Items{if item.Type=="dir"{names=append(names,item.Name)}}
		offset+=len(data.Embedded.Items)
		if len(data.Embedded.Items)==0||offset>=data.Embedded.Total{return names,nil}
	}
}

// DeleteDirectory removes a caller-validated snapshot directory.
func (c Client) DeleteDirectory(ctx context.Context,remote string)error{
	if !strings.HasPrefix(remote,"disk:/")&&!strings.HasPrefix(remote,"app:/"){return fmt.Errorf("invalid remote directory")}
	if strings.Count(remote,"/")<3{return fmt.Errorf("refusing to delete storage root")}
	return c.request(ctx,"DELETE","",remote,nil)
}

// ArchiveManifest reads and validates the completion marker for an archive.
func (c Client) ArchiveManifest(ctx context.Context,remote string)(Manifest,error){
	var m Manifest
	if err:=c.GetJSON(ctx,remote+"/manifest.json",&m);err!=nil{return m,err}
	if m.Version!=1 || m.Size<=0 || len(m.Parts)==0 {return m,fmt.Errorf("invalid manifest")}
	validHash:=regexp.MustCompile("^[0-9a-f]{64}$")
	var total int64
	for i,p:=range m.Parts{
		if p.Name!=fmt.Sprintf("archive.part%06d",i+1)||p.Size<=0||p.Size>PartSize||!validHash.MatchString(p.SHA256)||p.Size>m.Size-total{return m,fmt.Errorf("invalid manifest part")}
		total+=p.Size
	}
	if total!=m.Size{return m,fmt.Errorf("manifest size mismatch")}
	return m,nil
}
