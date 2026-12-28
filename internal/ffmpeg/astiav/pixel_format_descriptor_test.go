package astiav

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPixelFormatDescriptor(t *testing.T) {
	p := PixelFormatCuda

	d := p.Descriptor()
	require.NotNil(t, d)

	n := d.Name()
	require.NotNil(t, n)
	require.Equal(t, n, p.String())

	f := d.Flags()
	require.NotNil(t, f)
	require.True(t, f.Has(PixelFormatDescriptorFlagHwAccel))
}
