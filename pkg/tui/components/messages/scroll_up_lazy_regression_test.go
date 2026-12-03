package messages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupUnmaterializedScrollUp(t *testing.T, estimate func(m *model, above int)) (*model, int, int) {
	t.Helper()
	m := vprlLoad(t, 80, vprlAnchorSession(30))
	t.Cleanup(m.StopAnimations)
	_ = m.View()

	topSlot := m.slotAt(m.scrollOffset)
	require.Greater(t, topSlot, 5, "need unmaterialized history above viewport")
	above := topSlot - 1
	require.False(t, m.materialized(above), "slot above viewport should start unmaterialized")

	if estimate != nil {
		estimate(m, above)
	}
	m.userHasScrolled = true
	m.setScrollOffset(m.slotOffset(topSlot))
	_ = m.View()
	require.False(t, m.materialized(above), "slot above should remain unmaterialized before scroll")
	return m, topSlot, above
}

func TestScrollUpIntoUnmaterializedSlots(t *testing.T) {
	const wheelRows = wheelScrollAmount * defaultScrollAmount
	for _, tc := range []struct {
		name           string
		estimate, rows int
	}{
		{"underestimated", 1, wheelRows},
		{"overestimated", 40, wheelRows},
		{"growth exactly offsets wheel distance", -1, wheelRows},
		{"keyboard", 1, defaultScrollAmount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, above := setupUnmaterializedScrollUp(t, func(m *model, above int) {
				estimate := tc.estimate
				if estimate < 0 {
					m.measureSlot(above)
					estimate = m.slotBase[above] - tc.rows
					require.Positive(t, estimate)
					m.dropEntry(above)
				}
				m.setSlotBase(above, estimate)
			})
			if tc.rows == wheelRows {
				m.scrollByWheel(-1)
			} else {
				m.scrollUp()
			}
			_ = m.View()
			slot, local := m.locate(m.scrollOffset)
			require.Equal(t, above, slot)
			require.Equal(t, m.geom.Height(above)-tc.rows, local)
			require.False(t, m.materialized(0), "distant history must stay lazy")
		})
	}
}

func TestScrollPageUpIntoUnmaterializedSlots(t *testing.T) {
	m, topSlot, _ := setupUnmaterializedScrollUp(t, func(m *model, above int) {
		for i := max(0, above-10); i <= above; i++ {
			m.setSlotBase(i, 1)
		}
	})

	page := m.bodyHeight()
	m.scrollPageUp()
	_ = m.View()

	// The distance from the new top row to topSlot's start must equal exactly one page.
	assert.Equal(t, page, m.slotOffset(topSlot)-m.scrollOffset)
	assert.False(t, m.materialized(0), "distant history must stay unmaterialized")
}

func TestLargeUpwardWheelKeepsEstimatedDestinationSlot(t *testing.T) {
	m, _, above := setupUnmaterializedScrollUp(t, func(m *model, i int) {
		m.setSlotBase(i, 10*m.height)
	})
	m.scrollByWheel(-2 * m.height)
	_ = m.View()
	slot, _ := m.locate(m.scrollOffset)
	require.Equal(t, above, slot, "measuring a shorter destination must not land below the previous top row")
	require.False(t, m.materialized(0), "fast scrolling must not materialize the intervening transcript")
}

func TestScrollUpAfterWidthChangeBeforeNextFrame(t *testing.T) {
	for _, action := range []struct {
		name   string
		scroll func(*model)
	}{
		{"wheel", func(m *model) { m.scrollByWheel(-1) }},
		{"line", (*model).scrollUp},
		{"page", (*model).scrollPageUp},
	} {
		t.Run(action.name, func(t *testing.T) {
			for _, scrolled := range []bool{false, true} {
				reader := func(renderAfterResize bool) []string {
					m := vprlLoad(t, 120, vprlAnchorSession(30))
					t.Cleanup(m.StopAnimations)
					if scrolled {
						vprlFindAnchor(t, m)
					} else {
						_ = m.View()
					}
					m.SetSize(70, m.height)
					if renderAfterResize {
						_ = m.View()
					}
					action.scroll(m)
					return vprlTokenRe.FindAllString(m.View(), -1)
				}
				want := reader(true)
				require.NotEmpty(t, want)
				require.Equal(t, want, reader(false), "input must start at the rewrapped position; reader scrolled=%v", scrolled)
			}
		})
	}
}
