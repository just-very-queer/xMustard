<?php
class Sample
{
    // cx cyclo=1 cog=0 nest=0
    public function plain($a)
    {
        return $a + 1;
    }

    // cx cyclo=4 cog=6 nest=3
    public function nested($xs)
    {
        $n = 0;
        foreach ($xs as $x) {
            if ($x > 0) {
                for ($i = 0; $i < $x; $i++) {
                    $n += $i;
                }
            }
        }
        return $n;
    }

    // cx cyclo=4 cog=4 nest=1
    public function grade($n)
    {
        if ($n > 90) {
            return "a";
        } elseif ($n > 80) {
            return "b";
        } else if ($n > 70) {
            return "c";
        } else {
            return "d";
        }
    }

    // cx cyclo=5 cog=4 nest=1
    public function logic($a, $b, $c, $d)
    {
        if ($a && $b || $c && $d) {
            return true;
        }
        return false;
    }

    // cx cyclo=3 cog=1 nest=1
    public function kind($n)
    {
        switch ($n) {
            case 1:
                return "one";
            case 2:
                return "two";
            default:
                return "many";
        }
    }

    // cx cyclo=2 cog=2 nest=1
    public function fact($n)
    {
        if ($n <= 1) {
            return 1;
        }
        return $n * $this->fact($n - 1);
    }

    // cx cyclo=3 cog=3 nest=2
    public function safe($f)
    {
        try {
            return $f();
        } catch (Exception $e) {
            return $e->getMessage() ? 1 : 0;
        }
    }
}
