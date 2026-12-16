//go:build !mediakit_cloud_only

package manual

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mediakit-cli/internal/local/core"
	"mediakit-cli/internal/output"
)

func normalizeKey(key string) string {
	return strings.ReplaceAll(strings.TrimSpace(key), "-", "_")
}

func strParam(params map[string]any, key string) (string, bool) {
	value, ok := params[key]
	if !ok || value == nil {
		return "", false
	}
	text, ok := value.(string)
	if !ok {
		text = fmt.Sprint(value)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", false
	}
	return text, true
}

func reqStr(params map[string]any, key string) (string, error) {
	value, ok := strParam(params, key)
	if !ok {
		return "", fmt.Errorf("%s 是必填参数", key)
	}
	if err := core.ValidateSafeText(value, key); err != nil {
		return "", err
	}
	return value, nil
}

func floatParam(params map[string]any, key string) (float64, bool, error) {
	value, ok := params[key]
	if !ok || value == nil {
		return 0, false, nil
	}
	switch typed := value.(type) {
	case float64:
		return typed, true, nil
	case float32:
		return float64(typed), true, nil
	case int:
		return float64(typed), true, nil
	case int64:
		return float64(typed), true, nil
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil, err
	case string:
		text := strings.TrimSpace(typed)
		if text == "" {
			return 0, false, nil
		}
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%s 必须是数字", key)
		}
		return parsed, true, nil
	default:
		return 0, false, fmt.Errorf("%s 必须是数字", key)
	}
}

func floatParamDefault(params map[string]any, key string, def float64) (float64, error) {
	value, ok, err := floatParam(params, key)
	if err != nil {
		return 0, err
	}
	if !ok {
		return def, nil
	}
	return value, nil
}

func intParam(params map[string]any, key string) (int, bool, error) {
	value, ok, err := floatParam(params, key)
	if err != nil || !ok {
		return 0, ok, err
	}
	return int(value), true, nil
}

func intParamDefault(params map[string]any, key string, def int) (int, error) {
	value, ok, err := intParam(params, key)
	if err != nil {
		return 0, err
	}
	if !ok {
		return def, nil
	}
	return value, nil
}

func boolParam(params map[string]any, key string, def bool) (bool, error) {
	value, ok := params[key]
	if !ok || value == nil {
		return def, nil
	}
	switch typed := value.(type) {
	case bool:
		return typed, nil
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(typed))
		if err != nil {
			return false, fmt.Errorf("%s 必须是布尔值", key)
		}
		return parsed, nil
	default:
		return def, fmt.Errorf("%s 必须是布尔值", key)
	}
}

func stringSliceParam(params map[string]any, key string) ([]string, bool, error) {
	value, ok := params[key]
	if !ok || value == nil {
		return nil, false, nil
	}
	switch typed := value.(type) {
	case []string:
		return typed, len(typed) > 0, nil
	case []any:
		items := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
				items = append(items, text)
			}
		}
		return items, true, nil
	case string:
		text := strings.TrimSpace(typed)
		if text == "" {
			return nil, false, nil
		}
		items := []string{}
		if err := json.Unmarshal([]byte(text), &items); err != nil {
			items = []string{text}
		}
		return items, true, nil
	default:
		return nil, false, fmt.Errorf("%s 必须是字符串数组", key)
	}
}

func objectSliceParam(params map[string]any, key string) ([]map[string]any, bool, error) {
	value, ok := params[key]
	if !ok || value == nil {
		return nil, false, nil
	}
	var raw any = value
	if text, ok := value.(string); ok {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return nil, false, nil
		}
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, false, fmt.Errorf("%s 必须是对象数组", key)
		}
	}
	items, ok := raw.([]any)
	if !ok {
		if typed, ok := raw.([]map[string]any); ok {
			return typed, true, nil
		}
		return nil, false, fmt.Errorf("%s 必须是对象数组", key)
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("%s 必须是对象数组", key)
		}
		normalized := make(map[string]any, len(obj))
		for k, v := range obj {
			normalized[normalizeKey(k)] = v
		}
		out = append(out, normalized)
	}
	return out, true, nil
}

func objectParam(params map[string]any, key string) (map[string]any, bool, error) {
	value, ok := params[key]
	if !ok || value == nil {
		return nil, false, nil
	}
	var raw any = value
	if text, ok := value.(string); ok {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return nil, false, nil
		}
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, false, fmt.Errorf("%s 必须是对象", key)
		}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("%s 必须是对象", key)
	}
	normalized := make(map[string]any, len(obj))
	for k, v := range obj {
		normalized[normalizeKey(k)] = v
	}
	return normalized, true, nil
}

func materialize(ctx *core.ExecContext, key string) (string, string, error) {
	original, err := reqStr(ctx.Params, key)
	if err != nil {
		return "", "", err
	}
	path, err := core.MaterializeInput(ctx, original)
	if err != nil {
		return "", "", err
	}
	return path, original, nil
}

func materializeValue(ctx *core.ExecContext, value string) (string, error) {
	return core.MaterializeInput(ctx, strings.TrimSpace(value))
}

// outputPath mirrors generated.outputPathFor so local output naming stays consistent.
func outputPath(ctx *core.ExecContext, command string, ext string) (string, error) {
	outputWriter, err := output.NewWriter(ctx.OutputDir)
	if err != nil {
		return "", err
	}
	if ctx.OutputFile != "" {
		outputPath, resolveErr := output.ResolveAbsoluteOrWorkPath(ctx.WorkDir, ctx.OutputFile)
		if resolveErr != nil {
			return "", resolveErr
		}
		if mkdirErr := os.MkdirAll(filepath.Dir(outputPath), 0o755); mkdirErr != nil {
			return "", mkdirErr
		}
		return outputPath, nil
	}

	command = strings.TrimSpace(strings.ReplaceAll(command, "_", "-"))
	if command == "" {
		command = "output"
	}
	ext = strings.TrimSpace(ext)
	if ext == "" {
		ext = ".bin"
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}

	inputName := extractInputBaseName(ctx.Params)
	var filename string
	if inputName != "" {
		filename = fmt.Sprintf("%s_%s%s", inputName, command, ext)
	} else {
		filename = fmt.Sprintf("%s-%d%s", command, time.Now().UnixNano(), ext)
	}
	outputPath, err := outputWriter.ResolvePath(filename)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(outputPath); statErr == nil {
		randSuffix := fmt.Sprintf("%06d", rand.Intn(1000000))
		if inputName != "" {
			filename = fmt.Sprintf("%s_%s_%s%s", inputName, command, randSuffix, ext)
		} else {
			filename = fmt.Sprintf("%s-%s%s", command, randSuffix, ext)
		}
		outputPath, err = outputWriter.ResolvePath(filename)
		if err != nil {
			return "", err
		}
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(outputPath), 0o755); mkdirErr != nil {
		return "", mkdirErr
	}
	return outputPath, nil
}

func extractInputBaseName(params map[string]any) string {
	for _, key := range []string{"video_url", "image_url", "audio_url"} {
		if value, ok := params[key].(string); ok && strings.TrimSpace(value) != "" {
			return baseName(value)
		}
	}
	for _, key := range []string{"video_urls", "audio_urls", "images", "videos"} {
		raw, ok := params[key]
		if !ok {
			continue
		}
		switch typed := raw.(type) {
		case []string:
			if len(typed) > 0 {
				return baseName(typed[0])
			}
		case []any:
			if len(typed) > 0 {
				if text, ok := typed[0].(string); ok {
					return baseName(text)
				}
				if obj, ok := typed[0].(map[string]any); ok {
					for _, k := range []string{"video_url", "image_url", "url"} {
						if text, ok := obj[k].(string); ok {
							return baseName(text)
						}
					}
				}
			}
		}
	}
	return ""
}

func baseName(pathOrURL string) string {
	path := pathOrURL
	if parsed, err := url.Parse(pathOrURL); err == nil {
		if parsed.Path != "" {
			path = parsed.Path
		}
	}
	path = strings.ReplaceAll(path, "\\", "/")
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	name := strings.TrimSpace(strings.TrimSuffix(base, ext))
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return ""
	}
	return name
}

type mediaProbe struct {
	Duration float64
	Width    int
	Height   int
	Format   string
	PixFmt   string
	Codec    string
	HasAudio bool
	HasVideo bool
	Size     int64
}

type ffprobeJSON struct {
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		Size       string `json:"size"`
	} `json:"format"`
	Streams []struct {
		CodecType  string `json:"codec_type"`
		CodecName  string `json:"codec_name"`
		Width      int    `json:"width"`
		Height     int    `json:"height"`
		PixFmt     string `json:"pix_fmt"`
		Duration   string `json:"duration"`
		SampleRate string `json:"sample_rate"`
	} `json:"streams"`
}

func probeMedia(path string) (mediaProbe, error) {
	raw, err := core.RunFFprobe(
		"-v", "error",
		"-show_entries", "format=format_name,duration,size:stream=codec_type,codec_name,width,height,pix_fmt,duration,sample_rate",
		"-of", "json",
		path,
	)
	if err != nil {
		return mediaProbe{}, err
	}
	var parsed ffprobeJSON
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return mediaProbe{}, err
	}
	info := mediaProbe{
		Duration: parseFloatLoose(parsed.Format.Duration),
		Format:   parsed.Format.FormatName,
		Size:     int64(parseFloatLoose(parsed.Format.Size)),
	}
	for _, stream := range parsed.Streams {
		switch stream.CodecType {
		case "video":
			if !info.HasVideo {
				info.HasVideo = true
				info.Width = stream.Width
				info.Height = stream.Height
				info.PixFmt = stream.PixFmt
				info.Codec = stream.CodecName
				if info.Duration <= 0 {
					info.Duration = parseFloatLoose(stream.Duration)
				}
			}
		case "audio":
			info.HasAudio = true
			if !info.HasVideo && info.Duration <= 0 {
				info.Duration = parseFloatLoose(stream.Duration)
			}
		}
	}
	if info.Size <= 0 {
		if stat, err := os.Stat(path); err == nil {
			info.Size = stat.Size()
		}
	}
	return info, nil
}

func parseFloatLoose(value string) float64 {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0
	}
	return parsed
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// imageFormatExt maps an output_format enum value to a file extension.
func imageFormatExt(value string, inputPath string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "png":
		return ".png"
	case "jpeg", "jpg":
		return ".jpg"
	case "webp":
		return ".webp"
	default:
		ext := strings.ToLower(filepath.Ext(inputPath))
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp":
			return ext
		}
		return ".png"
	}
}

func imageFormatName(ext string) string {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return "jpeg"
	case ".webp":
		return "webp"
	default:
		return "png"
	}
}

func imageResult(outPath string) map[string]any {
	ext := filepath.Ext(outPath)
	format := imageFormatName(ext)
	result := map[string]any{
		"image_url":    outPath,
		"image_format": format,
	}
	if stat, err := os.Stat(outPath); err == nil {
		result["image_size"] = stat.Size()
	}
	if info, err := probeMedia(outPath); err == nil {
		if info.Width > 0 {
			result["image_width"] = info.Width
		}
		if info.Height > 0 {
			result["image_height"] = info.Height
		}
	}
	return result
}

// imageEncodeArgs returns encoder args for the output extension plus optional quality (1-100).
func imageEncodeArgs(outPath string, quality int, hasQuality bool) []string {
	switch imageFormatName(filepath.Ext(outPath)) {
	case "jpeg":
		q := 2
		if hasQuality {
			q = 31 - (quality*29)/100
			if q < 2 {
				q = 2
			}
			if q > 31 {
				q = 31
			}
		}
		return []string{"-frames:v", "1", "-q:v", strconv.Itoa(q)}
	case "webp":
		args := []string{"-frames:v", "1", "-c:v", "libwebp"}
		if hasQuality {
			args = append(args, "-quality", strconv.Itoa(quality))
		} else {
			args = append(args, "-quality", "80")
		}
		args = append(args, "-compression_level", "4")
		return args
	default:
		return []string{"-frames:v", "1", "-compression_level", "6"}
	}
}

func videoResult(outPath string, extra map[string]any) map[string]any {
	result := map[string]any{"video_url": outPath}
	if info, err := probeMedia(outPath); err == nil {
		if info.Duration > 0 {
			result["duration"] = info.Duration
		}
		if info.Height > 0 {
			short := info.Height
			if info.Width < info.Height {
				short = info.Width
			}
			result["resolution"] = resolutionFromShortSide(short)
		}
	}
	for k, v := range extra {
		if v != nil {
			result[k] = v
		}
	}
	return result
}

func resolutionFromShortSide(short int) string {
	switch {
	case short <= 0:
		return "480p"
	case short <= 240:
		return "240p"
	case short <= 360:
		return "360p"
	case short <= 480:
		return "480p"
	case short <= 540:
		return "540p"
	case short <= 720:
		return "720p"
	case short <= 1080:
		return "1080p"
	case short <= 1440:
		return "2k"
	default:
		return "4k"
	}
}

func audioResult(outPath string, extra map[string]any) map[string]any {
	result := map[string]any{"audio_url": outPath}
	if info, err := probeMedia(outPath); err == nil && info.Duration > 0 {
		result["duration"] = info.Duration
	}
	for k, v := range extra {
		if v != nil {
			result[k] = v
		}
	}
	return result
}

func even(value int) int {
	if value < 2 {
		return 2
	}
	if value%2 == 1 {
		return value - 1
	}
	return value
}

func h264EncodeArgs(bitrate string) []string {
	if bitrate == "" {
		bitrate = "2000k"
	}
	return []string{"-c:v", "libx264", "-preset", "veryfast", "-b:v", bitrate, "-pix_fmt", "yuv420p"}
}

func runFFmpegSeq(ctx *core.ExecContext, args ...string) ([]byte, error) {
	_ = ctx
	return core.RunFFmpeg(args...)
}

// findFontFile picks an available CJK-capable font file on the host.
func findFontFile() string {
	candidates := []string{
		`C:\Windows\Fonts\msyh.ttc`,
		`C:\Windows\Fonts\msyh.ttf`,
		`C:\Windows\Fonts\simhei.ttf`,
		`C:\Windows\Fonts\simsun.ttc`,
		`C:\Windows\Fonts\arial.ttf`,
		`/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc`,
		`/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc`,
		`/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf`,
		`/System/Library/Fonts/PingFang.ttc`,
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// escapeDrawtextValue escapes a literal value for use inside a drawtext option.
func escapeDrawtextValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `:`, `\:`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	value = strings.ReplaceAll(value, `%`, `\%`)
	return value
}

// filterPath escapes a file path for use inside a filtergraph option value.
func filterPath(path string) string {
	path = strings.ReplaceAll(path, `\`, `/`)
	path = strings.ReplaceAll(path, `:`, `\:`)
	path = strings.ReplaceAll(path, `'`, `\'`)
	return path
}

func writeTempText(ctx *core.ExecContext, prefix string, content string) (string, error) {
	path := filepath.Join(ctx.TempDir, fmt.Sprintf("%s-%d.txt", prefix, time.Now().UnixNano()))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return path, nil
}
