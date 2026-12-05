package subagent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"eicode/internal/llm"
)

const archiveSuffix = ".jsonl"

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func openArchive(dir, session string, create bool) (*os.Root, error) {
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	base, err := openDirectory(dir, os.Lstat, os.OpenRoot, 0o022)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	// Session IDs are opaque, not path components.
	hash := sha256.Sum256([]byte(session))
	name := hex.EncodeToString(hash[:])
	if create {
		if err := base.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return openDirectory(name, base.Lstat, base.OpenRoot, 0o077)
}

func openDirectory(name string, stat func(string) (fs.FileInfo, error), open func(string) (*os.Root, error), forbidden fs.FileMode) (*os.Root, error) {
	info, err := stat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&forbidden != 0 {
		return nil, fmt.Errorf("unsafe directory %q", name)
	}
	root, err := open(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&forbidden != 0 {
		root.Close()
		return nil, fmt.Errorf("directory %q changed while opening it", name)
	}
	return root, nil
}

func openRegular(root *os.Root, name string, forbidden fs.FileMode) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&forbidden != 0 {
		return nil, fmt.Errorf("unsafe file %q", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&forbidden != 0 {
		f.Close()
		return nil, fmt.Errorf("file %q changed while opening it", name)
	}
	return f, nil
}

// Each archive is a summary followed by its transcript, so listing need not
// decode messages, attachments or other large tool output.
func saveRecord(root *os.Root, record Record) error {
	temp := ".tmp-" + record.ID
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	enc := json.NewEncoder(f)
	err = enc.Encode(summary(record))
	if err == nil {
		err = enc.Encode(archiveMessages(record.Messages))
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(temp, record.ID+archiveSuffix)
}

func readRecord(root *os.Root, id, session string, detail bool) (Record, error) {
	f, err := openRegular(root, id+archiveSuffix, 0o077)
	if err != nil {
		return Record{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var record Record
	if err := dec.Decode(&record); err != nil {
		return Record{}, err
	}
	if record.ID != id || record.Session != session || record.Ended.IsZero() || record.Messages != nil {
		return Record{}, errors.New("invalid subagent archive header")
	}
	if detail {
		var messages []archiveMessage
		if err := dec.Decode(&messages); err != nil {
			return Record{}, err
		}
		if dec.Decode(new(json.RawMessage)) != io.EOF {
			return Record{}, errors.New("unexpected data after subagent transcript")
		}
		record.Messages = restoreMessages(messages)
	}
	return record, nil
}

func listArchive(dir, session string) []Record {
	root, err := openArchive(dir, session, false)
	if err != nil {
		return nil
	}
	defer root.Close()
	files, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil
	}
	var records []Record
	for _, file := range files {
		if id, found := strings.CutSuffix(file.Name(), archiveSuffix); found && validID(id) {
			if record, err := readRecord(root, id, session, false); err == nil {
				records = append(records, record)
			}
		}
	}
	return records
}

// llm.ToolResult deliberately omits local diagnostics and attachments from its
// JSON form. These fields belong in the private transcript as well.
type archivedToolResult struct {
	llm.ToolResult
	Diff, PermRuleID, PermReason, Spill string
	Calls                               []llm.NestedCall
	Images                              []archivedImage
}

type archivedImage struct {
	llm.Image
	Path string
}

type archivedToolUse struct {
	llm.ToolUse
	Input []byte // Preserve the original bytes, even if arguments were cut short.
}

type archiveBlock struct {
	llm.Block
	ToolUse    *archivedToolUse
	ToolResult *archivedToolResult
}

type archiveMessage struct {
	llm.Message
	Blocks []archiveBlock
}

func mapSlice[S, D any](values []S, convert func(S) D) []D {
	if values == nil {
		return nil
	}
	result := make([]D, len(values))
	for i, value := range values {
		result[i] = convert(value)
	}
	return result
}

func archiveMessages(messages []llm.Message) []archiveMessage {
	return mapSlice(messages, func(message llm.Message) archiveMessage {
		return archiveMessage{message, mapSlice(message.Blocks, func(block llm.Block) archiveBlock {
			var use *archivedToolUse
			if u := block.ToolUse; u != nil {
				use = &archivedToolUse{*u, u.Input}
			}
			var out *archivedToolResult
			if r := block.ToolResult; r != nil {
				out = &archivedToolResult{
					ToolResult: *r, Diff: r.Diff, PermRuleID: r.PermRuleID, PermReason: r.PermReason,
					Spill: r.Spill, Calls: r.Calls,
					Images: mapSlice(r.Images, func(image llm.Image) archivedImage { return archivedImage{image, image.Path} }),
				}
			}
			return archiveBlock{block, use, out}
		})}
	})
}

func restoreMessages(messages []archiveMessage) []llm.Message {
	return mapSlice(messages, func(message archiveMessage) llm.Message {
		message.Message.Blocks = mapSlice(message.Blocks, func(block archiveBlock) llm.Block {
			if u := block.ToolUse; u != nil {
				v := u.ToolUse
				v.Input = u.Input
				block.Block.ToolUse = &v
			}
			if r := block.ToolResult; r != nil {
				v := r.ToolResult
				v.Diff, v.PermRuleID, v.PermReason, v.Spill, v.Calls = r.Diff, r.PermRuleID, r.PermReason, r.Spill, r.Calls
				v.Images = mapSlice(r.Images, func(image archivedImage) llm.Image {
					image.Image.Path = image.Path
					return image.Image
				})
				block.Block.ToolResult = &v
			}
			return block.Block
		})
		return message.Message
	})
}

func cloneMessages(messages []llm.Message) []llm.Message {
	return mapSlice(messages, func(message llm.Message) llm.Message {
		message.Blocks = mapSlice(message.Blocks, func(block llm.Block) llm.Block {
			if block.ToolUse != nil {
				v := *block.ToolUse
				v.Input = slices.Clone(v.Input)
				block.ToolUse = &v
			}
			if block.ToolResult != nil {
				v := *block.ToolResult
				v.Calls = slices.Clone(v.Calls)
				v.Images = mapSlice(v.Images, func(image llm.Image) llm.Image {
					image.Data = slices.Clone(image.Data)
					return image
				})
				block.ToolResult = &v
			}
			return block
		})
		return message
	})
}
