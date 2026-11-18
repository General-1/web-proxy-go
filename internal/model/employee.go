// Package model defines the data the warehouse keeps: employees. The same
// structs are sent as JSON or XML, so every field carries both tags.
package model

import (
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"
)

const maxTextLength = 100

// Employee is one record of the data warehouse.
type Employee struct {
	XMLName    xml.Name `json:"-" xml:"employee"`
	ID         int      `json:"id" xml:"id"`
	Name       string   `json:"name" xml:"name"`
	Position   string   `json:"position" xml:"position"`
	Department string   `json:"department" xml:"department"`
	Salary     float64  `json:"salary" xml:"salary"`

	// Source is the data-source node that PUT the record (its From header).
	Source string `json:"source,omitempty" xml:"source,omitempty"`

	// UpdatedAt is set by the warehouse on every change. It drives the
	// If-Modified-Since pull and the last-writer-wins sync between nodes.
	UpdatedAt time.Time `json:"updatedAt" xml:"updatedAt"`
}

// Normalize trims the text fields.
func (e *Employee) Normalize() {
	e.Name = strings.TrimSpace(e.Name)
	e.Position = strings.TrimSpace(e.Position)
	e.Department = strings.TrimSpace(e.Department)
}

// Validate checks a full record (used by PUT and by replication).
func (e Employee) Validate() error {
	var problems []string
	if e.ID <= 0 {
		problems = append(problems, "id must be a positive integer")
	}
	if strings.TrimSpace(e.Name) == "" {
		problems = append(problems, "name is required")
	}
	problems = append(problems, checkText("name", e.Name)...)
	problems = append(problems, checkText("position", e.Position)...)
	problems = append(problems, checkText("department", e.Department)...)
	if e.Salary < 0 {
		problems = append(problems, "salary cannot be negative")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// SameData reports whether two records hold the same business data. The
// bookkeeping fields (Source, UpdatedAt) are ignored.
func SameData(a, b Employee) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Position == b.Position &&
		a.Department == b.Department && a.Salary == b.Salary
}

// EmployeePatch is the body of POST /employee/?id=N: only the fields that are
// present are changed. Pointers distinguish "absent" from "zero value".
type EmployeePatch struct {
	XMLName    xml.Name `json:"-" xml:"employee"`
	ID         *int     `json:"id,omitempty" xml:"id,omitempty"`
	Name       *string  `json:"name,omitempty" xml:"name,omitempty"`
	Position   *string  `json:"position,omitempty" xml:"position,omitempty"`
	Department *string  `json:"department,omitempty" xml:"department,omitempty"`
	Salary     *float64 `json:"salary,omitempty" xml:"salary,omitempty"`
}

// Validate checks the patch against the id taken from the URL.
func (p EmployeePatch) Validate(id int) error {
	var problems []string
	if p.ID != nil && *p.ID != id {
		problems = append(problems, fmt.Sprintf("id in the body (%d) does not match id in the URL (%d)", *p.ID, id))
	}
	if p.Name == nil && p.Position == nil && p.Department == nil && p.Salary == nil {
		problems = append(problems, "nothing to modify: send at least one of name, position, department, salary")
	}
	if p.Name != nil {
		if strings.TrimSpace(*p.Name) == "" {
			problems = append(problems, "name cannot be empty")
		}
		problems = append(problems, checkText("name", *p.Name)...)
	}
	if p.Position != nil {
		problems = append(problems, checkText("position", *p.Position)...)
	}
	if p.Department != nil {
		problems = append(problems, checkText("department", *p.Department)...)
	}
	if p.Salary != nil && *p.Salary < 0 {
		problems = append(problems, "salary cannot be negative")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ApplyTo copies the present fields onto e.
func (p EmployeePatch) ApplyTo(e *Employee) {
	if p.Name != nil {
		e.Name = strings.TrimSpace(*p.Name)
	}
	if p.Position != nil {
		e.Position = strings.TrimSpace(*p.Position)
	}
	if p.Department != nil {
		e.Department = strings.TrimSpace(*p.Department)
	}
	if p.Salary != nil {
		e.Salary = *p.Salary
	}
}

// EmployeeList is one page of GET /employees/?offset=&limit=.
type EmployeeList struct {
	XMLName xml.Name   `json:"-" xml:"employees"`
	Total   int        `json:"total" xml:"total,attr"`
	Offset  int        `json:"offset" xml:"offset,attr"`
	Limit   int        `json:"limit" xml:"limit,attr"`
	Items   []Employee `json:"items" xml:"employee"`
}

// Changes is the reply of GET /update/employees/ (the pull request): the
// records changed after Since. AsOf is the value to send as If-Modified-Since
// next time (it is also returned in the Last-Modified header).
type Changes struct {
	XMLName xml.Name   `json:"-" xml:"changes"`
	Since   time.Time  `json:"since" xml:"since,attr"`
	AsOf    time.Time  `json:"asOf" xml:"asOf,attr"`
	Items   []Employee `json:"items" xml:"employee"`
}

func checkText(field, v string) []string {
	if len(v) > maxTextLength {
		return []string{fmt.Sprintf("%s is longer than %d characters", field, maxTextLength)}
	}
	return nil
}
