package services

import (
	"encoding/csv"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/xuri/excelize/v2"

	"github.com/yogprajapati/truelead-backend/models"
)

// ParseResult is the aggregate outcome of streaming a parsed lead sheet:
// how many usable leads were found, any non-fatal warnings, and how many
// rows were dropped as duplicates within the same file. It does not hold
// the leads themselves — those are delivered incrementally via
// ParseUploadedFileStreaming's onChunk callback, so a large file is never
// held fully in memory at once.
type ParseResult struct {
	TotalLeads     int
	Warnings       []string
	DuplicateCount int
}

// leadChunkSize bounds how many parsed leads accumulate before being
// flushed to the caller's onChunk callback — a large upload's memory use
// is bounded by this constant, not by file size.
const leadChunkSize = 500

// columnAliases maps each Lead field to the header names we'll recognize
// for it, matched case-insensitively after trimming whitespace.
var columnAliases = map[string][]string{
	"company_name":   {"company name", "company", "companyname"},
	"contact_person": {"contact person", "contact", "contactperson"},
	"website":        {"website", "web site", "url"},
	"gst_number":     {"gst number", "gst", "gstno", "gstin"},
	"linkedin_url":   {"linkedin", "linkedin url", "linkedin/fb"},
	"facebook_url":   {"facebook", "facebook url", "fb"},
}

// rowSource abstracts row-by-row streaming over CSV and Excel inputs, so
// ParseUploadedFileStreaming's validation/dedup logic runs identically
// regardless of file type. Next returns io.EOF once past the last row.
type rowSource interface {
	Next() (row []string, err error)
	Close() error
}

// newRowSource dispatches on file extension and returns a streaming
// source over its rows, header row included.
func newRowSource(filename string, r io.Reader) (rowSource, error) {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".csv":
		return newCSVRowSource(r), nil
	case ".xlsx", ".xls":
		return newExcelRowSource(r)
	default:
		return nil, fmt.Errorf("unsupported file type %q: only .csv, .xlsx, .xls are supported", filepath.Ext(filename))
	}
}

// csvRowSource streams a CSV one record at a time via encoding/csv's own
// buffered reader — never reads the whole file into a [][]string.
type csvRowSource struct {
	r *csv.Reader
}

func newCSVRowSource(r io.Reader) *csvRowSource {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1 // rows may have fewer trailing columns than the header
	return &csvRowSource{r: cr}
}

func (s *csvRowSource) Next() ([]string, error) { return s.r.Read() }
func (s *csvRowSource) Close() error            { return nil }

// excelRowSource streams a sheet one row at a time via excelize's Rows
// iterator (not GetRows, which materializes every row up front).
type excelRowSource struct {
	f    *excelize.File
	rows *excelize.Rows
}

func newExcelRowSource(r io.Reader) (*excelRowSource, error) {
	f, err := excelize.OpenReader(r)
	if err != nil {
		return nil, fmt.Errorf("parse excel file: %w", err)
	}
	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		f.Close()
		return nil, fmt.Errorf("excel file has no sheets")
	}
	rows, err := f.Rows(sheets[0])
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("read sheet %q: %w", sheets[0], err)
	}
	return &excelRowSource{f: f, rows: rows}, nil
}

func (s *excelRowSource) Next() ([]string, error) {
	if !s.rows.Next() {
		if err := s.rows.Error(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	return s.rows.Columns()
}

func (s *excelRowSource) Close() error {
	rowsErr := s.rows.Close()
	fileErr := s.f.Close()
	if rowsErr != nil {
		return rowsErr
	}
	return fileErr
}

// ParseUploadedFileStreaming parses an uploaded .xlsx/.xls/.csv lead sheet
// one row at a time, delivering parsed leads to onChunk in bounded
// batches (see leadChunkSize) as they're found rather than accumulating
// the whole file's leads in memory. It never fails on a per-row problem —
// malformed or duplicate rows are skipped and recorded as warnings — but
// returns a hard error if the file can't be read at all, has no
// recognizable company-name column, or onChunk itself errors (e.g. a
// failed Mongo insert), in which case parsing stops immediately rather
// than continuing to buffer leads that can't be saved.
func ParseUploadedFileStreaming(filename string, r io.Reader, onChunk func([]models.Lead) error) (*ParseResult, error) {
	src, err := newRowSource(filename, r)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	header, err := src.Next()
	if err == io.EOF {
		return &ParseResult{Warnings: []string{"file is empty"}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read header row: %w", err)
	}

	cols, err := mapColumns(header)
	if err != nil {
		return nil, err
	}

	result := &ParseResult{}
	seen := make(map[string]bool)
	chunk := make([]models.Lead, 0, leadChunkSize)
	rowNum := 1 // the header itself is row 1

	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		if err := onChunk(chunk); err != nil {
			return fmt.Errorf("save parsed leads: %w", err)
		}
		chunk = make([]models.Lead, 0, leadChunkSize)
		return nil
	}

	for {
		row, err := src.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read row %d: %w", rowNum+1, err)
		}
		rowNum++

		if isBlankRow(row) {
			continue
		}
		if len(row) > len(header) {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("row %d: has more columns than the header, skipped", rowNum))
			continue
		}

		companyName := strings.TrimSpace(cell(row, cols["company_name"]))
		if companyName == "" {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("row %d: missing company name, skipped", rowNum))
			continue
		}

		website := strings.TrimSpace(cell(row, cols["website"]))
		dedupeKey := strings.ToLower(companyName) + "|" + strings.ToLower(website)
		if seen[dedupeKey] {
			result.DuplicateCount++
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("row %d: duplicate of an earlier row (%s), skipped", rowNum, companyName))
			continue
		}
		seen[dedupeKey] = true

		chunk = append(chunk, models.Lead{
			CompanyName:   companyName,
			ContactPerson: strings.TrimSpace(cell(row, cols["contact_person"])),
			Website:       website,
			GSTNumber:     strings.TrimSpace(cell(row, cols["gst_number"])),
			LinkedInURL:   strings.TrimSpace(cell(row, cols["linkedin_url"])),
			FacebookURL:   strings.TrimSpace(cell(row, cols["facebook_url"])),
			Status:        models.LeadStatusPending,
		})
		result.TotalLeads++

		if len(chunk) >= leadChunkSize {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}

	if result.TotalLeads == 0 {
		result.Warnings = append(result.Warnings, "no usable leads found in file")
	}
	return result, nil
}

// mapColumns matches the header row against columnAliases and returns each
// field's column index. CompanyName is required; all others default to -1
// (not present) if no matching header is found.
func mapColumns(header []string) (map[string]int, error) {
	normalized := make([]string, len(header))
	for i, h := range header {
		normalized[i] = strings.ToLower(strings.TrimSpace(h))
	}

	cols := make(map[string]int, len(columnAliases))
	for field, aliases := range columnAliases {
		cols[field] = -1
		for i, h := range normalized {
			if containsAlias(aliases, h) {
				cols[field] = i
				break
			}
		}
	}

	if cols["company_name"] == -1 {
		return nil, fmt.Errorf("no recognizable company name column found in header")
	}
	return cols, nil
}

func containsAlias(aliases []string, header string) bool {
	for _, a := range aliases {
		if a == header {
			return true
		}
	}
	return false
}

// cell safely reads a column by index, returning "" if the index is
// unmapped (-1) or the row doesn't have that many columns.
func cell(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return row[idx]
}

func isBlankRow(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}
