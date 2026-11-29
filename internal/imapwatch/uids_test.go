package imapwatch

import (
	"math"
	"reflect"
	"testing"

	"github.com/emersion/go-imap/v2"
)

func TestUIDsAbove(t *testing.T) {
	tests := []struct {
		name     string
		set      imap.NumSet
		after    imap.UID
		limit    int
		want     []uint32
		wantMore bool
	}{
		{
			name: "nothing found",
			set:  imap.UIDSet(nil), after: 5, limit: 10,
		},
		{
			name: "all new",
			set:  imap.UIDSetNum(6, 7, 9), after: 5, limit: 10,
			want: []uint32{6, 7, 9},
		},
		{
			// A search for "n:*" matches the newest message even when its
			// UID is below n.
			name: "the newest message is not new",
			set:  imap.UIDSetNum(5), after: 5, limit: 10,
		},
		{
			name: "older UIDs are dropped",
			set:  imap.UIDSet{{Start: 3, Stop: 8}}, after: 5, limit: 10,
			want: []uint32{6, 7, 8},
		},
		{
			name: "ranges out of order and overlapping",
			set:  imap.UIDSet{{Start: 20, Stop: 21}, {Start: 9, Stop: 7}, {Start: 8, Stop: 10}}, after: 5, limit: 10,
			want: []uint32{7, 8, 9, 10, 20, 21},
		},
		{
			name: "open-ended ranges are ignored",
			set:  imap.UIDSet{{Start: 6, Stop: 0}, {Start: 0, Stop: 0}, {Start: 7, Stop: 7}}, after: 5, limit: 10,
			want: []uint32{7},
		},
		{
			name: "cut at the limit",
			set:  imap.UIDSet{{Start: 6, Stop: 9}}, after: 5, limit: 3,
			want: []uint32{6, 7, 8}, wantMore: true,
		},
		{
			name: "exactly the limit",
			set:  imap.UIDSet{{Start: 6, Stop: 8}}, after: 5, limit: 3,
			want: []uint32{6, 7, 8},
		},
		{
			name: "an absurd range costs no more than the limit",
			set:  imap.UIDSet{{Start: 1, Stop: math.MaxUint32}}, after: 0, limit: 2,
			want: []uint32{1, 2}, wantMore: true,
		},
		{
			name: "the highest possible UID",
			set:  imap.UIDSet{{Start: math.MaxUint32 - 1, Stop: math.MaxUint32}}, after: math.MaxUint32 - 1, limit: 10,
			want: []uint32{math.MaxUint32},
		},
		{
			name: "sequence numbers are not UIDs",
			set:  imap.SeqSetNum(6, 7), after: 5, limit: 10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, more := uidsAbove(tt.set, tt.after, tt.limit)
			if !reflect.DeepEqual(got, tt.want) || more != tt.wantMore {
				t.Errorf("got %v (more %v), want %v (more %v)", got, more, tt.want, tt.wantMore)
			}
		})
	}
}

func TestHighestUID(t *testing.T) {
	tests := []struct {
		set  imap.NumSet
		want imap.UID
	}{
		{imap.UIDSet(nil), 0},
		{imap.UIDSetNum(8), 8},
		{imap.UIDSet{{Start: 3, Stop: 8}, {Start: 12, Stop: 10}}, 12},
		{imap.UIDSet{{Start: 4, Stop: 0}}, 4},
		{imap.SeqSetNum(9), 0},
	}
	for _, tt := range tests {
		if got := highestUID(tt.set); got != tt.want {
			t.Errorf("highestUID(%v) = %d, want %d", tt.set, got, tt.want)
		}
	}
}
