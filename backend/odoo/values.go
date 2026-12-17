package odoo

import "encoding/json"

// Odoo returns false for empty fields; these types read false as the zero value.

type odooString string

func (s *odooString) UnmarshalJSON(b []byte) error {
	if string(b) == "false" || string(b) == "null" {
		*s = ""
		return nil
	}
	var v string
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*s = odooString(v)
	return nil
}

type odooInt int64

func (n *odooInt) UnmarshalJSON(b []byte) error {
	if string(b) == "false" || string(b) == "null" {
		*n = 0
		return nil
	}
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*n = odooInt(v)
	return nil
}
