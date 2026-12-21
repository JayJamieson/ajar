// SPDX-License-Identifier: MIT

package whatwg

import "strconv"

// Parts returns the URL API getters' values.
func (u *URL) Parts() map[string]any {
	host, hostname, port := "", "", ""
	if u.Host != nil {
		host, hostname = *u.Host, *u.Host
		if u.Port != nil {
			port = strconv.Itoa(*u.Port)
			host += ":" + port
		}
	}
	search, hash := "", ""
	if u.Query != nil && *u.Query != "" {
		search = "?" + *u.Query
	}
	if u.Fragment != nil && *u.Fragment != "" {
		hash = "#" + *u.Fragment
	}
	query := any(nil)
	if u.Query != nil {
		query = *u.Query
	}
	return map[string]any{
		"href": u.String(), "origin": u.Origin(), "protocol": u.Scheme + ":",
		"username": u.Username, "password": u.Password, "host": host, "hostname": hostname,
		"port": port, "pathname": u.PathString(), "search": search, "hash": hash,
		"query": query,
	}
}

// Set runs the URL API setter named prop with value. Only "href" can fail;
// the other setters ignore input they cannot use, as the standard specifies.
func (u *URL) Set(prop, value string) error {
	switch prop {
	case "href":
		parsed, err := Parse(value, nil)
		if err != nil {
			return err
		}
		*u = *parsed
	case "protocol":
		basicParse(value+":", nil, u, schemeStart)
	case "username", "password":
		if u.cannotHaveUsernamePasswordPort() {
			return nil
		}
		enc := percentEncodeString(value, userinfoSet)
		if prop == "username" {
			u.Username = enc
		} else {
			u.Password = enc
		}
	case "host":
		if !u.Opaque {
			basicParse(value, nil, u, hostState)
		}
	case "hostname":
		if !u.Opaque {
			basicParse(value, nil, u, hostnameState)
		}
	case "port":
		if u.cannotHaveUsernamePasswordPort() {
			return nil
		}
		if value == "" {
			u.Port = nil
		} else {
			basicParse(value, nil, u, portState)
		}
	case "pathname":
		if !u.Opaque {
			u.Path = nil
			basicParse(value, nil, u, pathStart)
		}
	case "search":
		if value == "" {
			u.Query = nil
			u.stripTrailingSpacesFromOpaquePath()
			return nil
		}
		if value[0] == '?' {
			value = value[1:]
		}
		u.Query = ptr("")
		basicParse(value, nil, u, queryState)
	case "hash":
		if value == "" {
			u.Fragment = nil
			u.stripTrailingSpacesFromOpaquePath()
			return nil
		}
		if value[0] == '#' {
			value = value[1:]
		}
		u.Fragment = ptr("")
		basicParse(value, nil, u, fragmentState)
	}
	return nil
}

// SetQuery sets the query to an already serialized value, or null, as
// URLSearchParams's update steps do.
func (u *URL) SetQuery(q *string) {
	u.Query = q
	if q == nil {
		u.stripTrailingSpacesFromOpaquePath()
	}
}
