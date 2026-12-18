package media

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

// LocalStore 将媒体对象限制在单一根目录内，并使用临时文件与原子硬链接完成提交。
type LocalStore struct {
	root            string
	removeTemporary func(string) error
}

func NewLocalStore(root string) (*LocalStore, error) {
	absolute, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil || strings.TrimSpace(root) == "" {
		return nil, errors.New("媒体存储目录无效")
	}
	if err := os.MkdirAll(absolute, 0700); err != nil {
		return nil, fmt.Errorf("创建媒体存储目录: %w", err)
	}
	s := &LocalStore{root: absolute}
	s.removeTemporary = s.remove
	return s, nil
}

func (s *LocalStore) SaveImage(ctx context.Context, id, mimeType string, data []byte) (string, error) {
	ext, _ := imageExtension(mimeType)
	return s.saveObject(ctx, "images", ".image-", id, ext, data)
}

func (s *LocalStore) SaveVideo(ctx context.Context, id, mimeType string, data []byte) (string, error) {
	ext, _ := mediafile.VideoExtension(mimeType)
	return s.saveObject(ctx, "videos", ".video-", id, ext, data)
}

// stage creates the temp file exclusively beside the final object. Root
// resolves all components relative to the store, including symbolic links.
func (s *LocalStore) stage(ctx context.Context, kind, prefix, id, ext string) (*os.File, string, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", "", err
	}
	if ext == "" || len(id) < 2 || !filepath.IsLocal(id) || strings.ContainsAny(id, "/\\") || id[:2] == ".." {
		return nil, "", "", errors.New("媒体存储参数无效")
	}
	dir := filepath.Join(kind, id[:2])
	key := filepath.Join(dir, id+ext)
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return nil, "", "", err
	}
	defer root.Close()
	if err := root.MkdirAll(dir, 0700); err != nil {
		return nil, "", "", fmt.Errorf("创建媒体目录: %w", err)
	}
	if _, err := root.Lstat(key); err == nil {
		return nil, "", "", errors.New("媒体对象已存在")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", "", err
	}
	temp := filepath.Join(dir, prefix+rand.Text())
	f, err := root.OpenFile(temp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, "", "", fmt.Errorf("创建媒体临时文件: %w", err)
	}
	return f, temp, filepath.ToSlash(key), nil
}

func (s *LocalStore) BeginVideoUpload(ctx context.Context, id, mimeType string) (string, string, error) {
	ext, _ := mediafile.VideoExtension(mimeType)
	f, temp, key, err := s.stage(ctx, "videos", ".video-", id, ext)
	if err != nil {
		return "", "", err
	}
	if err := f.Close(); err != nil {
		_ = s.removeTemporary(temp)
		return "", "", err
	}
	// The upload API streams into an absolute path. Keep the internal
	// commit and abort operations confined to a relative staging name.
	return filepath.Join(s.root, temp), key, nil
}

func (s *LocalStore) videoTemp(path string) (string, error) {
	temp, err := filepath.Rel(s.root, path)
	if err != nil || !filepath.IsLocal(temp) || filepath.Dir(filepath.Dir(temp)) != "videos" || !strings.HasPrefix(filepath.Base(temp), ".video-") {
		return "", errors.New("视频临时文件路径无效")
	}
	return temp, nil
}

func (s *LocalStore) CommitVideoUpload(ctx context.Context, tempPath, storageKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	temp, err := s.videoTemp(tempPath)
	if err != nil {
		return err
	}
	key := filepath.FromSlash(storageKey)
	if filepath.Dir(key) != filepath.Dir(temp) || strings.HasPrefix(filepath.Base(key), ".") {
		return errors.New("视频提交目标无效")
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(temp)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("视频临时文件无效")
	}
	// Windows FlushFileBuffers requires write access. Do not truncate.
	file, err := root.OpenFile(temp, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("打开视频临时文件: %w", err)
	}
	return s.commit(ctx, file, temp, key)
}

func (s *LocalStore) AbortVideoUpload(_ context.Context, tempPath string) error {
	if strings.TrimSpace(tempPath) == "" {
		return nil
	}
	temp, err := s.videoTemp(tempPath)
	if err != nil {
		return err
	}
	if err := s.removeTemporary(temp); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *LocalStore) saveObject(ctx context.Context, kind, prefix, id, ext string, data []byte) (string, error) {
	f, temp, key, err := s.stage(ctx, kind, prefix, id, ext)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		s.cleanup(temp)
		return "", fmt.Errorf("写入媒体: %w", err)
	}
	if err := s.commit(ctx, f, temp, filepath.FromSlash(key)); err != nil {
		s.cleanup(temp)
		return "", err
	}
	return key, nil
}

func (s *LocalStore) commit(ctx context.Context, file *os.File, temp, key string) error {
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		return fmt.Errorf("同步媒体文件: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	// Link is the no-replace fence even if another writer won after stage.
	if err := root.Link(temp, key); err != nil {
		return fmt.Errorf("提交媒体文件: %w", err)
	}
	s.cleanup(temp)
	return nil
}

func (s *LocalStore) cleanup(temp string) {
	var err error
	for range 2 {
		err = s.removeTemporary(temp)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	slog.Warn("media_temp_cleanup_failed", "path", temp, "error", err)
}

func (s *LocalStore) Open(ctx context.Context, storageKey string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := objectKey(storageKey)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenInRoot(s.root, key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("打开媒体文件: %w", err)
	}
	return file, nil
}

func (s *LocalStore) Delete(ctx context.Context, storageKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := objectKey(storageKey)
	if err != nil {
		return err
	}
	if err := s.remove(key); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return fmt.Errorf("删除媒体文件: %w", err)
	}
	return nil
}

func (s *LocalStore) remove(key string) error {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(key)
}

func objectKey(raw string) (string, error) {
	key := filepath.Clean(filepath.FromSlash(strings.TrimSpace(raw)))
	if key == "." || !filepath.IsLocal(key) {
		return "", errors.New("媒体存储路径无效")
	}
	return key, nil
}

func imageExtension(mimeType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg":
		return ".jpg", true
	case "image/png":
		return ".png", true
	case "image/webp":
		return ".webp", true
	case "image/svg+xml":
		return ".svg", true
	case "image/gif":
		return ".gif", true
	default:
		return "", false
	}
}

// SweepTemporary handles interrupted uploads only. Never follow links or
// unlink a committed object, even when it shares the staging file's inode.
func (s *LocalStore) SweepTemporary(ctx context.Context, before time.Time) error {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, kind := range []struct{ dir, prefix string }{{"images", ".image-"}, {"videos", ".video-"}} {
		err = fs.WalkDir(root.FS(), kind.dir, func(name string, entry fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if strings.Count(name, "/") > 1 {
					return fs.SkipDir
				}
				return nil
			}
			suffix, ok := strings.CutPrefix(entry.Name(), kind.prefix)
			if !ok || len(suffix) != 26 || !entry.Type().IsRegular() || strings.Count(name, "/") != 2 {
				return nil
			}
			info, e := entry.Info()
			if errors.Is(e, os.ErrNotExist) {
				return nil
			}
			if e != nil {
				return e
			}
			if info.Mode().IsRegular() && info.ModTime().Before(before) {
				if e := root.Remove(filepath.FromSlash(name)); !errors.Is(e, os.ErrNotExist) {
					return e
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
