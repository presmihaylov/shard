package cli

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/presmihaylov/shard/pkg/size"
)

// sizeMiB is a size flag that takes a unit suffix and keeps whole MiB, so --memory and --disk share one parser.
type sizeMiB struct{ mib *int64 }

func (s sizeMiB) String() string {
	if s.mib == nil {
		return "0"
	}

	return strconv.FormatInt(*s.mib, 10)
}

func (s sizeMiB) Set(value string) error {
	n, err := size.ParseMiB(value)
	if err != nil {
		return err
	}
	*s.mib = n

	return nil
}

// optionalMiB is a size flag that stays nil until it is given, so an explicit 0 differs from an omitted flag.
type optionalMiB struct{ mib **int64 }

func (o optionalMiB) String() string {
	if o.mib == nil || *o.mib == nil {
		return ""
	}

	return strconv.FormatInt(**o.mib, 10)
}

func (o optionalMiB) Set(value string) error {
	n, err := size.ParseMiB(value)
	if err != nil {
		return err
	}
	*o.mib = &n

	return nil
}

// capBytes is a cap flag that takes a size such as 64GiB and keeps it in bytes; a cap of 0 would refuse every image, so it is refused.
type capBytes struct{ bytes *int64 }

func (c capBytes) String() string {
	if c.bytes == nil {
		return "0"
	}

	return strconv.FormatInt(*c.bytes, 10)
}

func (c capBytes) Set(value string) error {
	n, err := size.ParseMiB(value)
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("want a cap above 0")
	}
	if n > math.MaxInt64/size.MiB {
		return fmt.Errorf("%s is too large to count", value)
	}
	*c.bytes = n * size.MiB

	return nil
}

// capCount is a cap flag that takes a whole count above 0.
type capCount struct{ n *int64 }

func (c capCount) String() string {
	if c.n == nil {
		return "0"
	}

	return strconv.FormatInt(*c.n, 10)
}

func (c capCount) Set(value string) error {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return fmt.Errorf("want a whole number above 0, got %q", value)
	}
	*c.n = n

	return nil
}
